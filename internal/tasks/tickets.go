package tasks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"
)

// The kinds of ticket: a preview of a service's port, or a terminal.
const (
	TicketPreview  = "preview"
	TicketTerminal = "terminal"
)

// ticketBytes is how many random bytes a ticket holds.
const ticketBytes = 32

// errNoTicket answers a ticket that is unknown, expired or of another
// kind.
var errNoTicket = errors.New("no such ticket")

// ticket is a stored ticket.
type ticket struct {
	hash      string
	kind      string
	task      int64
	userID    string
	port      int
	expiresAt time.Time
	used      bool
}

// hashTicket is how a ticket is stored: the hex SHA-256 of its text.
func hashTicket(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// mintTicket stores a new ticket of the kind for task n and the user,
// with the port of a preview, valid for ttl from the runner's clock, and
// answers it and its expiry.
func (r *Runner) mintTicket(ctx context.Context, kind string, n int64, userID string, port int, ttl time.Duration) (string, time.Time, error) {
	b := make([]byte, ticketBytes)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	raw := base64.RawURLEncoding.EncodeToString(b)
	expires := r.now().Add(ttl)
	var portValue any
	if kind == TicketPreview {
		portValue = port
	}
	err := r.write(func() error {
		_, err := r.db.ExecContext(ctx,
			`INSERT INTO outpost_tickets (ticket_hash, kind, task_number, user_id, port, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			hashTicket(raw), kind, n, userID, portValue, format(expires))
		return err
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return raw, expires, nil
}

// findTicket reads the ticket raw of the kind; one unknown, of another
// kind or past its expiry by the runner's clock answers errNoTicket. A
// ticket is valid up to and including its expires_at.
func (r *Runner) findTicket(ctx context.Context, raw, kind string) (*ticket, error) {
	tk := &ticket{hash: hashTicket(raw)}
	var port sql.NullInt64
	var expires string
	var used sql.NullString
	err := r.db.QueryRowContext(ctx,
		`SELECT kind, task_number, user_id, port, expires_at, used_at FROM outpost_tickets WHERE ticket_hash = ?`, tk.hash,
	).Scan(&tk.kind, &tk.task, &tk.userID, &port, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoTicket
	}
	if err != nil {
		return nil, err
	}
	tk.port, tk.used = int(port.Int64), used.Valid
	tk.expiresAt, err = time.Parse(time.RFC3339Nano, expires)
	if err != nil {
		return nil, err
	}
	if tk.kind != kind || r.now().After(tk.expiresAt) {
		return nil, errNoTicket
	}
	return tk, nil
}
