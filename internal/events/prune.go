package events

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
)

// PruneEvery is how often a running server deletes old events.
const PruneEvery = time.Hour

// Retention is how long an event is kept.
const Retention = 7 * 24 * time.Hour

// Prune deletes every event more than Retention older than now and
// remembers the highest id it deleted in outpost_events_state, so that a
// client asking for a deleted id is told it is too old.
func Prune(ctx context.Context, db *apikit.DB, now time.Time) error {
	cutoff := now.Add(-Retention).UTC().Format(audit.TimeLayout)
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		var highest sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM outpost_events WHERE at < ?`, cutoff).Scan(&highest); err != nil {
			return err
		}
		if !highest.Valid {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM outpost_events WHERE at < ?`, cutoff); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE outpost_events_state SET pruned_through = MAX(pruned_through, ?) WHERE id = 1`, highest.Int64)
		return err
	})
}

// PrunedThrough is the highest id Prune deleted, 0 when it deleted none.
func PrunedThrough(ctx context.Context, db *apikit.DB) (int64, error) {
	var id int64
	err := db.SqlDB.QueryRowContext(ctx, `SELECT pruned_through FROM outpost_events_state WHERE id = 1`).Scan(&id)
	return id, err
}

// StartPruner prunes every interval until the returned stop is called;
// stop waits for a prune in progress.
func StartPruner(ctx context.Context, db *apikit.DB, every time.Duration, now func() time.Time) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := Prune(ctx, db, now()); err != nil && ctx.Err() == nil {
					slog.Warn("pruning the events", "error", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
