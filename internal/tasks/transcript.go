package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// MaxToolOutput is how many bytes of a tool result's output the transcript
// keeps.
const MaxToolOutput = 65536

// The paging of GET /tasks/:n/transcript.
const (
	defaultPage = 200
	maxPage     = 500
)

// The refusals of GET /tasks/:n/transcript.
const (
	MsgBadLimit = "limit must be 1 to 500"
	MsgBadAfter = "after must be a sequence number"
)

// Event is a transcript event as the API answers it. Author is the sending
// member's user id for a user event, null for the others.
type Event struct {
	Seq    int64           `json:"seq"`
	At     string          `json:"at"`
	Kind   string          `json:"kind"`
	Author *string         `json:"author"`
	Data   json.RawMessage `json:"data"`
}

// Page is the answer of GET /tasks/:n/transcript: the events in order and
// the sequence number to continue after, null when no later event exists.
type Page struct {
	Events    []Event `json:"events"`
	NextAfter *int64  `json:"next_after"`
}

// AppendEvent stores an event at the end of the task's transcript, with
// the sequence number after the task's last, taken in the insert's own
// transaction so that concurrent appends leave no gap. author is "" for
// every kind but user. It returns the event's sequence number.
func AppendEvent(ctx context.Context, db *sql.DB, taskID, kind, author string, data map[string]any) (int64, error) {
	if data == nil {
		data = map[string]any{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = events.WithTx(ctx, db, func(tx *sql.Tx) error {
		var n int64
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT number, owner_id FROM outpost_tasks WHERE id = ?`, taskID).Scan(&n, &owner); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM outpost_transcript WHERE task_id = ?`, taskID).Scan(&seq); err != nil {
			return err
		}
		var by any
		if author != "" {
			by = author
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO outpost_transcript (task_id, seq, at, kind, author, data) VALUES (?, ?, ?, ?, ?, ?)`,
			taskID, seq, time.Now().UTC().Format(audit.TimeLayout), kind, by, string(raw)); err != nil {
			return fmt.Errorf("appending to the transcript: %w", err)
		}
		_, err := events.Publish(ctx, tx, events.Task(events.TaskTranscript, n, owner, map[string]any{
			"seq": seq, "kind": kind, "author": by, "data": json.RawMessage(raw),
		}))
		return err
	})
	return seq, err
}

// AppendTranscript appends the driver's event ev to task n's transcript
// with its event task.transcript, both in one transaction, through the
// runner's write, and returns its sequence number.
func (r *Runner) AppendTranscript(ctx context.Context, n int64, ev agent.Event) (int64, error) {
	var seq int64
	err := r.write(func() error {
		var id string
		if err := r.db.QueryRowContext(ctx, `SELECT id FROM outpost_tasks WHERE number = ?`, n).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errNoTask
			}
			return err
		}
		var err error
		seq, err = AppendEvent(ctx, r.db, id, ev.Kind, "", eventData(ev))
		return err
	})
	return seq, err
}

// eventData is what the transcript stores of a driver's event: its data,
// with a tool result's output cut to MaxToolOutput bytes, at a character's
// start.
func eventData(ev agent.Event) map[string]any {
	if ev.Kind != agent.KindTool {
		return ev.Data
	}
	out, ok := ev.Data["output"].(string)
	if !ok || len(out) <= MaxToolOutput {
		return ev.Data
	}
	cut := MaxToolOutput
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	data := make(map[string]any, len(ev.Data))
	for k, v := range ev.Data {
		data[k] = v
	}
	data["output"] = out[:cut]
	return data
}

// readPage reads the events of the task after the sequence number after,
// at most limit of them.
func readPage(ctx context.Context, db *sql.DB, taskID string, after int64, limit int) (Page, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT seq, at, kind, author, data FROM outpost_transcript
		  WHERE task_id = ? AND seq > ? ORDER BY seq LIMIT ?`, taskID, after, limit+1)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	p := Page{Events: []Event{}}
	for rows.Next() {
		var e Event
		var author sql.NullString
		var data string
		if err := rows.Scan(&e.Seq, &e.At, &e.Kind, &author, &data); err != nil {
			return Page{}, err
		}
		if author.Valid && author.String != "" {
			e.Author = &author.String
		}
		e.Data = json.RawMessage(data)
		p.Events = append(p.Events, e)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	// One row more than the limit says whether a later event exists.
	if len(p.Events) > limit {
		p.Events = p.Events[:limit]
		next := p.Events[limit-1].Seq
		p.NextAfter = &next
	}
	return p, nil
}

// transcript serves GET /tasks/:n/transcript?after=&limit=.
func (h *Handlers) transcript(c echo.Context) error {
	t, err := h.owned(c)
	if err != nil {
		return err
	}
	limit := defaultPage
	if v := c.QueryParam("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPage {
			return echo.NewHTTPError(http.StatusBadRequest, MsgBadLimit)
		}
		limit = n
	}
	var after int64
	if v := c.QueryParam("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return echo.NewHTTPError(http.StatusBadRequest, MsgBadAfter)
		}
		after = n
	}
	p, err := readPage(c.Request().Context(), h.DB.SqlDB, t.id, after, limit)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, p)
}
