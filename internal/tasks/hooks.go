package tasks

import (
	"context"
	"database/sql"
	"sync"
)

// Querier reads the database, in a transaction or not.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// The hooks other packages register, so that they reach the tasks without
// this package importing them.
var hooks struct {
	mu        sync.Mutex
	onArchive []func(ctx context.Context, tx *sql.Tx, n int64) error
	status    func(ctx context.Context, q Querier, n int64, state, viewerID string) string
}

// OnArchive registers fn to run in the transaction that archives a task:
// an error rolls the archive back.
func OnArchive(fn func(ctx context.Context, tx *sql.Tx, n int64) error) {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	hooks.onArchive = append(hooks.onArchive, fn)
}

// SetStatus registers fn as the status of task n in a state for the
// viewer, which the task view and list then carry; it replaces the one
// before. Without one the view has no status.
func SetStatus(fn func(ctx context.Context, q Querier, n int64, state, viewerID string) string) {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	hooks.status = fn
}

// runArchiveHooks runs the archive hooks for task n in tx.
func runArchiveHooks(ctx context.Context, tx *sql.Tx, n int64) error {
	hooks.mu.Lock()
	fns := append([]func(context.Context, *sql.Tx, int64) error(nil), hooks.onArchive...)
	hooks.mu.Unlock()
	for _, fn := range fns {
		if err := fn(ctx, tx, n); err != nil {
			return err
		}
	}
	return nil
}

// statusOf is task n's status for the viewer, "" without a status hook.
func statusOf(ctx context.Context, q Querier, n int64, state, viewerID string) string {
	hooks.mu.Lock()
	fn := hooks.status
	hooks.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn(ctx, q, n, state, viewerID)
}
