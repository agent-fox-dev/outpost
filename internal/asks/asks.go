package asks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
)

// The types of an ask.
const (
	TypeRequest  = "request"
	TypeDecision = "decision"
)

// The states of an ask.
const (
	StateOpen      = "open"
	StateAnswered  = "answered"
	StateCancelled = "cancelled"
)

// Person is a member as an ask names them.
type Person struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// Ask is a stored request or decision.
type Ask struct {
	ID         string
	Type       string
	TaskNumber int64 // 0 for an item's decision
	ItemRef    string
	Kind       string
	Text       string // a request's question, a decision's title
	Body       string
	Options    []string // [] for a question
	ToID       string
	ToUsername string
	State      string
	Answer     string
	Comment    string
	AnsweredBy *Person
	AnsweredAt string
	Source     string
	CreatedAt  string
}

// askColumns are the columns scanAsk reads, the addressee's and the
// answerer's usernames joined.
const askColumns = `a.id, a.type, COALESCE(a.task_number, 0), COALESCE(a.item_ref, ''), a.kind, a.text, a.body, a.options,
	a.to_id, COALESCE(tu.username, ''), a.state, COALESCE(a.answer, ''), COALESCE(a.comment, ''),
	COALESCE(a.answered_by, ''), COALESCE(au.username, ''), COALESCE(a.answered_at, ''), a.source, a.created_at`

// askFrom is the FROM clause askColumns reads.
const askFrom = ` FROM outpost_asks a LEFT JOIN users tu ON tu.id = a.to_id LEFT JOIN users au ON au.id = a.answered_by`

type scanner interface{ Scan(dest ...any) error }

func scanAsk(row scanner) (Ask, error) {
	var a Ask
	var options, byID, byName string
	if err := row.Scan(&a.ID, &a.Type, &a.TaskNumber, &a.ItemRef, &a.Kind, &a.Text, &a.Body, &options,
		&a.ToID, &a.ToUsername, &a.State, &a.Answer, &a.Comment, &byID, &byName, &a.AnsweredAt, &a.Source, &a.CreatedAt); err != nil {
		return Ask{}, err
	}
	a.Options = []string{}
	if err := json.Unmarshal([]byte(options), &a.Options); err != nil {
		return Ask{}, err
	}
	if byID != "" {
		a.AnsweredBy = &Person{ID: byID, Username: byName}
	}
	return a, nil
}

// ErrNotFound is an ask that does not exist.
var ErrNotFound = errors.New("no such ask")

// Load reads the ask id; ErrNotFound when there is none.
func Load(ctx context.Context, q Querier, id string) (Ask, error) {
	a, err := scanAsk(q.QueryRowContext(ctx, `SELECT `+askColumns+askFrom+` WHERE a.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Ask{}, ErrNotFound
	}
	return a, err
}

// Querier reads the database, in a transaction or not.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Insert stores the open ask a, its created_at from the context's clock,
// and answers it as stored.
func Insert(ctx context.Context, tx *sql.Tx, a Ask) (Ask, error) {
	if a.Options == nil {
		a.Options = []string{}
	}
	options, err := json.Marshal(a.Options)
	if err != nil {
		return Ask{}, err
	}
	a.State = StateOpen
	a.CreatedAt = format(clock.From(ctx)())
	var task any
	if a.TaskNumber != 0 {
		task = a.TaskNumber
	}
	var item any
	if a.ItemRef != "" {
		item = a.ItemRef
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_asks (id, type, task_number, item_ref, kind, text, body, options,
		to_id, state, source, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Type, task, item, a.Kind, a.Text, a.Body, string(options), a.ToID, a.State, a.Source, a.CreatedAt); err != nil {
		return Ask{}, err
	}
	return Load(ctx, tx, a.ID)
}

// format is a time as the store keeps it.
func format(t time.Time) string { return t.UTC().Format(audit.TimeLayout) }

// usernameOf is the user's username, "" for none.
func usernameOf(ctx context.Context, q Querier, userID string) string {
	var name string
	_ = q.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, userID).Scan(&name)
	return name
}

// cancelOpen cancels task n's open asks in tx but its rule decisions,
// which outlive it; no handler runs.
func cancelOpen(ctx context.Context, tx *sql.Tx, n int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE task_number = ? AND state = ? AND kind <> ?`,
		StateCancelled, n, StateOpen, KindRule)
	return err
}
