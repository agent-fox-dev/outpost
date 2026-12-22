package tasks

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The modes of a message: queue waits for the agent's turn to end, steer
// is written to the agent during its turn.
const (
	ModeQueue = "queue"
	ModeSteer = "steer"
)

// The states of a message.
const (
	MessageQueued    = "queued"
	MessageDelivered = "delivered"
	MessageCancelled = "cancelled"
	MessageWithdrawn = "withdrawn"
)

// The refusals of the message endpoints.
const (
	MsgBadText          = "text must be 1 to 100000 bytes"
	MsgBadMode          = "mode must be queue or steer"
	MsgArchived         = "task is archived"
	MsgFailed           = "task failed; retry it first"
	MsgCannotSteer      = "codex takes messages between turns; send it queued"
	MsgMessageNotFound  = "message not found"
	MsgAlreadyDelivered = "message already delivered"
)

// maxMessageSize is the largest message text, in bytes.
const maxMessageSize = 100000

// The errors of the runner's message calls.
var (
	errArchived        = errors.New(MsgArchived)
	errFailed          = errors.New(MsgFailed)
	errNoMessage       = errors.New(MsgMessageNotFound)
	errAlreadyDelivers = errors.New(MsgAlreadyDelivered)
)

// Message is a message to a task as the API answers it.
type Message struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Mode      string `json:"mode"`
	State     string `json:"state"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	// Source is what sent it: SourceMessage, SourceCheckin, SourceCI,
	// SourceComment or SourceAnswer.
	Source string `json:"-"`
}

// The sources of a message, stored in outpost_messages.source.
const (
	SourceMessage = "message"
	SourceCheckin = "checkin"
	SourceCI      = "ci"
	// SourceComment is a diff comment's message, SourceAnswer the message
	// of an answer to a request.
	SourceComment = "comment"
	SourceAnswer  = "answer"
)

// sourceOf is the source of a message sent for the wake reason.
func sourceOf(reason string) string {
	switch reason {
	case "a check-in":
		return SourceCheckin
	case "a CI result":
		return SourceCI
	case "a comment":
		return SourceComment
	case "an answer":
		return SourceAnswer
	}
	return SourceMessage
}

const messageColumns = `id, text, mode, state, author_id, created_at, source`

func scanMessage(row scanner) (Message, error) {
	var m Message
	err := row.Scan(&m.ID, &m.Text, &m.Mode, &m.State, &m.Author, &m.CreatedAt, &m.Source)
	return m, err
}

// now is the time of a stored row.
func now() string { return time.Now().UTC().Format(audit.TimeLayout) }

// oldestQueued reads the oldest message queued for the task;
// sql.ErrNoRows when none is.
func oldestQueued(ctx context.Context, db *sql.DB, taskID string) (Message, error) {
	return scanMessage(db.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM outpost_messages WHERE task_id = ? AND state = ? ORDER BY ahead DESC, created_at, rowid LIMIT 1`,
		taskID, MessageQueued))
}

// Message takes the message text of the member author to task n, under
// the task's lock. An archived or failed task refuses it. To an idle task
// it is delivered at once as the next turn, whatever its mode. To a task
// queued or starting, or working with mode queue, it is stored queued: its
// user event is appended when it is delivered, after the turns before it.
// With mode steer to a working task its user event is appended, then it is
// written to the agent during the current turn; Codex cannot take it
// (agent.ErrCannotSteer), and nothing is stored.
func (r *Runner) Message(ctx context.Context, n int64, author, text, mode string) (Message, error) {
	unlock := r.lock(n)
	defer unlock()
	ctx = context.WithoutCancel(ctx)
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return Message{}, err
	}
	switch {
	case t.archivedAt.Valid:
		return Message{}, errArchived
	case t.state == StateFailed:
		return Message{}, errFailed
	case t.state == StateOffered:
		return Message{}, errOffered
	}
	m := Message{ID: uuid.NewString(), Text: text, Mode: mode, State: MessageQueued, Author: author, CreatedAt: now()}
	// A person's message, whose text the text hooks see.
	store := func() error { return r.storeMessageWith(ctx, t, m, TextMessage) }

	if t.state == StateWorking && mode == ModeSteer {
		if t.agent == accounts.AgentCodex {
			return Message{}, agent.ErrCannotSteer
		}
		// With no run, the agent has just ended; the end of its run
		// moves the task on and delivers the message queued.
		if ar := r.currentRun(n); ar != nil {
			m.State = MessageDelivered
			if err := store(); err != nil {
				return Message{}, err
			}
			r.appendEvent(ctx, t, agent.KindUser, author, map[string]any{"text": text, "mode": mode})
			if err := ar.run.Send(text); err != nil {
				r.notice(ctx, t, "the agent did not take the message: "+err.Error())
			}
			return m, nil
		}
	}
	if err := store(); err != nil {
		return Message{}, err
	}
	if t.state == StateAsleep {
		// Queued, and the task woken to deliver it.
		woke, err := r.wakeLocked(ctx, t, "a message")
		if err != nil {
			return Message{}, err
		}
		if woke {
			if _, err := r.Admit(ctx, n); err != nil {
				return Message{}, err
			}
		}
		return m, nil
	}
	if t.state == StateIdle {
		// Behind any message still queued, as the next turn.
		if err := r.advance(ctx, n, StateIdle); err != nil {
			return Message{}, err
		}
		return readMessage(ctx, r.db, t.id, m.ID)
	}
	return m, nil
}

// storeMessage stores the task's message m in its state, with the event
// task.message, through the runner's write.
func (r *Runner) storeMessage(ctx context.Context, t *task, m Message) error {
	return r.storeMessageWith(ctx, t, m, "")
}

// storeMessageWith is storeMessage running the text hooks for the text of
// kind (none for "") in the same transaction.
func (r *Runner) storeMessageWith(ctx context.Context, t *task, m Message, kind string) error {
	var delivered any
	if m.State == MessageDelivered {
		delivered = m.CreatedAt
	}
	return r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO outpost_messages (id, task_id, author_id, text, mode, state, created_at, delivered_at, source)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				m.ID, t.id, m.Author, m.Text, m.Mode, m.State, m.CreatedAt, delivered, cmp.Or(m.Source, SourceMessage)); err != nil {
				return err
			}
			if err := publishMessage(ctx, tx, t.number, t.ownerID, m.ID, m.State); err != nil {
				return err
			}
			if kind == "" {
				return nil
			}
			return textWritten(ctx, tx, t.number, m.Author, kind, m.Text)
		})
	})
}

// readMessage reads the task's message id.
func readMessage(ctx context.Context, db *sql.DB, taskID, id string) (Message, error) {
	m, err := scanMessage(db.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM outpost_messages WHERE task_id = ? AND id = ?`, taskID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, errNoMessage
	}
	return m, err
}

// Withdraw withdraws the queued message id of task n for its sender,
// under the task's lock, so that it is never delivered. A message of
// another sender, or one no longer queued or delivered, is not found.
func (r *Runner) Withdraw(ctx context.Context, n int64, id, sender string) error {
	unlock := r.lock(n)
	defer unlock()
	ctx = context.WithoutCancel(ctx)
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return err
	}
	m, err := readMessage(ctx, r.db, t.id, id)
	if err != nil {
		return err
	}
	switch {
	case m.Author != sender || (m.State != MessageQueued && m.State != MessageDelivered):
		return errNoMessage
	case m.State == MessageDelivered:
		return errAlreadyDelivers
	}
	return r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `UPDATE outpost_messages SET state = ? WHERE id = ? AND state = ?`,
				MessageWithdrawn, id, MessageQueued)
			if err != nil {
				return err
			}
			if changed, _ := res.RowsAffected(); changed == 0 {
				return nil
			}
			return publishMessage(ctx, tx, t.number, t.ownerID, id, MessageWithdrawn)
		})
	})
}

// queued reads the messages queued for the task, oldest first.
func queued(ctx context.Context, db *sql.DB, taskID string) ([]Message, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+messageColumns+` FROM outpost_messages WHERE task_id = ? AND state = ? ORDER BY ahead DESC, created_at, rowid`,
		taskID, MessageQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// sendMessage serves POST /tasks/:n/messages {text, mode}.
func (h *Handlers) sendMessage(c echo.Context) error {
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
	if !ok || body == "" || len(body) > maxMessageSize {
		return bad(MsgBadText)
	}
	mode, present, ok := text(fields, "mode")
	switch {
	case !present:
		mode = ModeQueue
	case !ok || (mode != ModeQueue && mode != ModeSteer):
		return bad(MsgBadMode)
	}
	if err := h.driverAccount(c, t, me); err != nil {
		return err
	}
	m, err := h.Runner.Message(c.Request().Context(), t.number, me, body, mode)
	switch {
	case errors.Is(err, errArchived), errors.Is(err, errFailed), errors.Is(err, errOffered):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, agent.ErrCannotSteer):
		return echo.NewHTTPError(http.StatusConflict, MsgCannotSteer)
	case errors.Is(err, errNoTask):
		return echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
	case err != nil:
		return err
	}
	return c.JSON(http.StatusCreated, m)
}

// messages serves GET /tasks/:n/messages: the queued messages, oldest
// first.
func (h *Handlers) messages(c echo.Context) error {
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	list, err := queued(c.Request().Context(), h.DB.SqlDB, t.id)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string][]Message{"messages": list})
}

// withdraw serves DELETE /tasks/:n/messages/:id: a Driver withdraws their
// own queued message, the owner anyone's.
func (h *Handlers) withdraw(c echo.Context) error {
	t, role, err := h.taskAt(c, RoleDriver)
	if err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	sender := me
	if m, err := readMessage(ctx, h.DB.SqlDB, t.id, c.Param("id")); err == nil && m.Author != me {
		if role < RoleOwner {
			return echo.NewHTTPError(http.StatusForbidden, MsgOnlyOwner)
		}
		sender = m.Author
	}
	err = h.Runner.Withdraw(ctx, t.number, c.Param("id"), sender)
	switch {
	case errors.Is(err, errNoMessage), errors.Is(err, errNoTask):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case errors.Is(err, errAlreadyDelivers):
		return echo.NewHTTPError(http.StatusConflict, MsgAlreadyDelivered)
	case err != nil:
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
