// Package guard holds an agent's risky actions in auto mode until a
// reviewer or a person allows them.
package guard

import (
	"context"
	"database/sql"
)

// Querier reads with a *sql.DB or a *sql.Tx.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// TurnOf answers task n's current turn, counted from 1, and the mode it
// started with; 0 and "" before the first.
func TurnOf(ctx context.Context, q Querier, n int64) (int64, string, error) {
	var turn int64
	var mode string
	err := q.QueryRowContext(ctx, `SELECT turn, turn_mode FROM outpost_tasks WHERE number = ?`, n).Scan(&turn, &mode)
	return turn, mode, err
}
