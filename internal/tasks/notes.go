package tasks

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/notes"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The sources of the messages a session start queues: the notes for the
// session, and a prompt delivered after them.
const (
	SourceNote   = "note"
	SourcePrompt = "prompt"
)

// NotesHeader begins every message of the notes of a session.
const NotesHeader = "Notes for this session; follow them:"

// maxNotesMessage is the size every message of notes stays under, in
// bytes.
const maxNotesMessage = 100000

// How far ahead of the queue a session's messages go (outpost_messages.
// ahead).
const (
	aheadNotes  = 2
	aheadPrompt = 1
)

// The thread's entry types.
const (
	ThreadNote    = "note"
	ThreadComment = "comment"
	ThreadMention = "mention"
)

// postNote serves POST /tasks/:n/notes {text}: the owner's or a Driver's
// note for the task's next session, stored pending; an asleep task is
// woken with the reason "a note".
func (h *Handlers) postNote(c echo.Context) error {
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	body, _, ok := text(fields, "text")
	if !ok || !notes.ValidText(body) {
		return bad(notes.MsgBadText)
	}
	if t.archivedAt.Valid {
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	}
	ctx := c.Request().Context()
	n, err := h.Runner.addNote(ctx, t, me, body)
	if err != nil {
		return err
	}
	if err := h.Runner.Wake(ctx, t.number, "a note"); err != nil && !errors.Is(err, errFailed) && !errors.Is(err, errArchived) {
		return err
	}
	return c.JSON(http.StatusCreated, n)
}

// addNote stores the author's note for task t with its thread entry.
func (r *Runner) addNote(ctx context.Context, t *task, author, text string) (notes.Note, error) {
	var n notes.Note
	err := r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			var err error
			if n, err = notes.Add(ctx, tx, notes.Task(t.number), author, text, r.now()); err != nil {
				return err
			}
			if err := addThread(ctx, tx, t.number, ThreadNote, n.ID, n.CreatedAt); err != nil {
				return err
			}
			return textWritten(ctx, tx, t.number, author, TextNote, text)
		})
	})
	return n, err
}

// addThread adds the entry of type typ and id to task n's thread in tx.
func addThread(ctx context.Context, tx *sql.Tx, n int64, typ, id, at string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO outpost_task_thread (task_number, type, ref_id, created_at) VALUES (?, ?, ?, ?)`,
		n, typ, id, at)
	return err
}

// notesMessages are the texts of the messages that deliver the notes: as
// few as keep each under maxNotesMessage bytes, split between notes, each
// beginning with NotesHeader and listing its notes oldest first.
func notesMessages(pending []notes.Note) []string {
	var out []string
	cur := ""
	for _, n := range pending {
		line := "\n- " + cmp.Or(n.Author.Username, n.Author.ID) + ": " + n.Text
		if cur != "" && len(cur)+len(line) >= maxNotesMessage {
			out = append(out, cur)
			cur = ""
		}
		if cur == "" {
			cur = NotesHeader
		}
		cur += line
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// queueNotes queues task t's pending notes as Outpost's messages ahead of
// every queued message, marks them delivered, and reports whether there
// were any; task t's lock is held.
func (r *Runner) queueNotes(ctx context.Context, t *task) (bool, error) {
	queued := false
	err := r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			pending, err := notes.Pending(ctx, tx, notes.Task(t.number))
			if err != nil || len(pending) == 0 {
				return err
			}
			for _, text := range notesMessages(pending) {
				if err := queueAhead(ctx, tx, t, AuthorOutpost, text, SourceNote, aheadNotes); err != nil {
					return err
				}
			}
			ids := make([]string, len(pending))
			for i, n := range pending {
				ids[i] = n.ID
			}
			queued = true
			return notes.MarkDelivered(ctx, tx, ids, r.now())
		})
	})
	return queued, err
}

// queuePrompt queues task t's prompt, as the owner's message, behind the
// notes of its first session and ahead of every other queued message,
// and marks it sent; task t's lock is held.
func (r *Runner) queuePrompt(ctx context.Context, t *task) error {
	return r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			if err := queueAhead(ctx, tx, t, t.ownerID, t.prompt, SourcePrompt, aheadPrompt); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET prompt_sent = 1 WHERE id = ?`, t.id)
			return err
		})
	})
}

// queueAhead stores a queued message of task t in tx, ahead of the queue
// by ahead.
func queueAhead(ctx context.Context, tx *sql.Tx, t *task, author, text, source string, ahead int) error {
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outpost_messages (id, task_id, author_id, text, mode, state, created_at, source, ahead)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, t.id, author, text, ModeQueue, MessageQueued, now(), source, ahead); err != nil {
		return err
	}
	return publishMessage(ctx, tx, t.number, t.ownerID, id, MessageQueued)
}

// sessionNotes queues, at the start of task t's session, its pending
// notes as its first turn, and, when its prompt was not sent yet, the
// prompt behind them; it reports whether the prompt went in the queue.
// Task t's lock is held.
func (r *Runner) sessionNotes(ctx context.Context, t *task) (bool, error) {
	queued, err := r.queueNotes(ctx, t)
	if err != nil || !queued || t.promptSent {
		return false, err
	}
	if err := r.queuePrompt(ctx, t); err != nil {
		return false, err
	}
	t.promptSent = true
	return true, nil
}

// relaunching reports, once, whether the agent of task n is started by a
// runner that did not start its session: the relaunch of an idle task's
// agent after a server restart, which is a session start.
func (r *Runner) relaunching(n int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.session(n)
	if s.begun {
		return false
	}
	s.begun = true
	return true
}
