package accounts

import (
	"context"
	"database/sql"
	"errors"
)

// ErrNoAccount is the error Resolve returns, as a NoAccountError, when
// neither the member nor the team has an account for the agent.
var ErrNoAccount = errors.New("connect an account")

// NoAccountError says which agent the member must connect an account for.
type NoAccountError struct {
	Agent string
}

func (e NoAccountError) Error() string { return "connect an account for " + e.Agent }

// Is makes errors.Is(err, ErrNoAccount) true.
func (e NoAccountError) Is(target error) bool { return target == ErrNoAccount }

// Resolve chooses the account a member's session for the agent runs on: the
// member's own account for the agent, a subscription before an API key and
// within a kind the one stored last; else the team's key for the agent
// stored first; else a NoAccountError. Another member's account is never
// chosen.
func Resolve(ctx context.Context, db *sql.DB, memberID, agent string) (Account, error) {
	if memberID != "" {
		a, err := queryOne(ctx, db,
			`SELECT id, owner_id, agent, kind, name, created_at FROM outpost_agent_accounts
			  WHERE owner_id = ? AND agent = ?
			  ORDER BY CASE kind WHEN 'subscription' THEN 0 ELSE 1 END, rowid DESC
			  LIMIT 1`, memberID, agent)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return a, err
		}
	}
	a, err := queryOne(ctx, db,
		`SELECT id, owner_id, agent, kind, name, created_at FROM outpost_agent_accounts
		  WHERE owner_id = '' AND agent = ?
		  ORDER BY rowid
		  LIMIT 1`, agent)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, NoAccountError{Agent: agent}
	}
	return a, err
}

func queryOne(ctx context.Context, db *sql.DB, query string, args ...any) (Account, error) {
	var a Account
	err := db.QueryRowContext(ctx, query, args...).
		Scan(&a.ID, &a.OwnerID, &a.Agent, &a.Kind, &a.Name, &a.CreatedAt)
	if err != nil {
		return Account{}, err
	}
	a.Team = a.OwnerID == ""
	return a, nil
}
