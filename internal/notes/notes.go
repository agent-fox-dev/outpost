// Package notes stores the notes people leave for a subject's next
// session: a task's, or an item's. A note is pending until it is
// delivered, at the start of that session.
package notes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/audit"
)

// The kinds of subject a note is for.
const (
	KindTask = "task"
	KindItem = "item"
)

// The states of a note.
const (
	StatePending   = "pending"
	StateDelivered = "delivered"
)

// MaxText is the longest note, in Unicode code points.
const MaxText = 10000

// MsgBadText refuses a note's text that is empty or too long.
const MsgBadText = "note must be 1 to 10000 characters"

// ValidText reports whether text is a note's text: 1 to MaxText code
// points.
func ValidText(text string) bool {
	n := utf8.RuneCountInString(text)
	return n >= 1 && n <= MaxText
}

// Subject is what a note is for: a task, Ref its number, or an item, Ref
// its ref.
type Subject struct {
	Kind string
	Ref  string
}

// Task is the subject of task n.
func Task(n int64) Subject { return Subject{Kind: KindTask, Ref: strconv.FormatInt(n, 10)} }

// MarshalJSON writes {kind, ref}, a task's ref as its number.
func (s Subject) MarshalJSON() ([]byte, error) {
	var ref any = s.Ref
	if s.Kind == KindTask {
		if n, err := strconv.ParseInt(s.Ref, 10, 64); err == nil {
			ref = n
		}
	}
	return json.Marshal(map[string]any{"kind": s.Kind, "ref": ref})
}

// Author is a note's author as the API names one.
type Author struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// Note is a note as the API answers it.
type Note struct {
	ID        string  `json:"id"`
	Subject   Subject `json:"subject"`
	Author    Author  `json:"author"`
	Text      string  `json:"text"`
	State     string  `json:"state"`
	CreatedAt string  `json:"created_at"`
}

// Querier is what reads notes: a database or a transaction.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Add stores the author's note for the subject in tx, pending, created
// at, and answers it.
func Add(ctx context.Context, tx *sql.Tx, subject Subject, authorID, text string, at time.Time) (Note, error) {
	n := Note{ID: uuid.NewString(), Subject: subject, Author: Author{ID: authorID}, Text: text, State: StatePending,
		CreatedAt: at.UTC().Format(audit.TimeLayout)}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outpost_notes (id, subject_kind, subject_ref, author_id, text, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		n.ID, subject.Kind, subject.Ref, authorID, text, n.State, n.CreatedAt); err != nil {
		return Note{}, fmt.Errorf("storing a note: %w", err)
	}
	_ = tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, authorID).Scan(&n.Author.Username)
	return n, nil
}

// columns are a note's columns, read by scan.
const columns = `n.id, n.subject_kind, n.subject_ref, n.author_id, COALESCE(u.username, ''), n.text, n.state, n.created_at`

// from joins a note to its author.
const from = ` FROM outpost_notes n LEFT JOIN users u ON u.id = n.author_id`

func scan(row interface{ Scan(...any) error }) (Note, error) {
	var n Note
	err := row.Scan(&n.ID, &n.Subject.Kind, &n.Subject.Ref, &n.Author.ID, &n.Author.Username, &n.Text, &n.State, &n.CreatedAt)
	return n, err
}

// Pending reads the subject's pending notes, oldest first.
func Pending(ctx context.Context, q Querier, subject Subject) ([]Note, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+columns+from+
		` WHERE n.subject_kind = ? AND n.subject_ref = ? AND n.state = ? ORDER BY n.created_at, n.rowid`,
		subject.Kind, subject.Ref, StatePending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Get reads note id; sql.ErrNoRows when there is none.
func Get(ctx context.Context, q Querier, id string) (Note, error) {
	return scan(q.QueryRowContext(ctx, `SELECT `+columns+from+` WHERE n.id = ?`, id))
}

// MarkDelivered marks the notes ids delivered at, in tx.
func MarkDelivered(ctx context.Context, tx *sql.Tx, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{StateDelivered, at.UTC().Format(audit.TimeLayout)}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := tx.ExecContext(ctx, `UPDATE outpost_notes SET state = ?, delivered_at = ? WHERE id IN (?`+
		strings.Repeat(", ?", len(ids)-1)+`)`, args...)
	return err
}
