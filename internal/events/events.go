// Package events records every change clients follow as an event, written
// in the change's own transaction, and serves the events a caller may see.
//
// An event's id only grows: apikit opens SQLite with immediate
// transactions, so a transaction holds the write lock from its start and
// ids are given in the order the changes commit. A stream reads the table
// after the last id it wrote, woken by Commit, so live delivery and replay
// are the same read.
package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
)

// The types of this package's events.
const (
	TaskCreated    = "task.created"
	TaskState      = "task.state"
	TaskTranscript = "task.transcript"
	TaskMessage    = "task.message"
	TaskArchived   = "task.archived"
	WorkspaceState = "workspace.state"
)

// Event is one recorded change: its id, its time (RFC 3339 UTC with
// milliseconds), its type, the task or workspace it is about, and its
// data. OwnerID is the owner of the event's task, "" for other events; it
// decides visibility and is never sent.
type Event struct {
	ID          int64           `json:"id"`
	At          string          `json:"at"`
	Type        string          `json:"type"`
	TaskNumber  *int64          `json:"task_number,omitempty"`
	WorkspaceID *string         `json:"workspace_id,omitempty"`
	OwnerID     string          `json:"-"`
	Data        json.RawMessage `json:"data"`
}

// Task is an event of the type about task n of the owner, with the data.
func Task(typ string, n int64, owner string, data any) Event {
	return Event{Type: typ, TaskNumber: &n, OwnerID: owner, Data: marshal(data)}
}

// Workspace is an event of the type about workspace id, with the data.
func Workspace(typ, id string, data any) Event {
	return Event{Type: typ, WorkspaceID: &id, Data: marshal(data)}
}

// marshal is data's JSON; data that cannot be marshalled is an empty
// object, which Publish refuses.
func marshal(data any) json.RawMessage {
	if data == nil {
		return json.RawMessage(`{}`)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	return raw
}

// Publish records e in tx, with the next id and the time now, and returns
// its id. The caller commits tx through Commit, so that the event is
// stored with its change, or neither is.
func Publish(ctx context.Context, tx *sql.Tx, e Event) (int64, error) {
	if e.Data == nil {
		return 0, fmt.Errorf("event %s: data is not JSON", e.Type)
	}
	var task, workspace, owner any
	if e.TaskNumber != nil {
		task = *e.TaskNumber
	}
	if e.WorkspaceID != nil {
		workspace = *e.WorkspaceID
	}
	if e.OwnerID != "" {
		owner = e.OwnerID
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO outpost_events (at, type, task_number, workspace_id, owner_id, data) VALUES (?, ?, ?, ?, ?, ?)`,
		time.Now().UTC().Format(audit.TimeLayout), e.Type, task, workspace, owner, string(e.Data))
	if err != nil {
		return 0, fmt.Errorf("recording the event %s: %w", e.Type, err)
	}
	return res.LastInsertId()
}

// Commit commits tx and wakes every stream, which reads the events
// committed after its last.
func Commit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	wake()
	return nil
}

// WithTx runs fn in a transaction of db, committed through Commit when fn
// succeeds and rolled back otherwise.
func WithTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return Commit(tx)
}

// The notifier: a channel closed at each commit and replaced, so that a
// waiter that took it before the commit is woken.
var (
	notifyMu sync.Mutex
	notifyCh = make(chan struct{})
)

func wake() {
	notifyMu.Lock()
	close(notifyCh)
	notifyCh = make(chan struct{})
	notifyMu.Unlock()
}

// Changed answers a channel closed at the next commit of an event.
func Changed() <-chan struct{} {
	notifyMu.Lock()
	defer notifyMu.Unlock()
	return notifyCh
}

// columns are the columns scanEvent reads, in its order.
const columns = `id, at, type, task_number, workspace_id, owner_id, data`

type scanner interface{ Scan(...any) error }

func scanEvent(row scanner) (Event, error) {
	var e Event
	var task sql.NullInt64
	var workspace, owner sql.NullString
	var data string
	if err := row.Scan(&e.ID, &e.At, &e.Type, &task, &workspace, &owner, &data); err != nil {
		return e, err
	}
	if task.Valid {
		e.TaskNumber = &task.Int64
	}
	if workspace.Valid {
		e.WorkspaceID = &workspace.String
	}
	e.OwnerID = owner.String
	e.Data = json.RawMessage(data)
	return e, nil
}

// page reads at most limit events after the id, in id order.
func page(ctx context.Context, db *sql.DB, after int64, limit int) ([]Event, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+columns+` FROM outpost_events WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
