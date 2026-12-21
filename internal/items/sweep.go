package items

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// SweepVolumes deletes the volume of every item that became done or
// abandoned more than tasks.VolumeRetention before now and whose files are
// not deleted yet, and sets the item's files_deleted_at; the item and its
// thread stay. An item that ended before ended_at was kept counts from its
// updated_at. A volume that does not exist counts as deleted. A volume the
// engine fails to delete is left for the next sweep, and its error joined
// into the answer.
func SweepVolumes(ctx context.Context, db *sql.DB, eng engine.Engine, now time.Time) error {
	cutoff := format(now.Add(-tasks.VolumeRetention))
	rows, err := db.QueryContext(ctx,
		`SELECT number FROM outpost_items
		 WHERE state IN (?, ?) AND COALESCE(ended_at, updated_at) < ? AND files_deleted_at IS NULL ORDER BY number`,
		StateDone, StateAbandoned, cutoff)
	if err != nil {
		return fmt.Errorf("listing the items ended before %s: %w", cutoff, err)
	}
	var due []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		due = append(due, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	deletedAt := format(now)
	for _, n := range due {
		if err := tasks.RemoveVolume(ctx, eng, Volume(n)); err != nil {
			errs = append(errs, fmt.Errorf("deleting the volume of item %d: %w", n, err))
			continue
		}
		if _, err := db.ExecContext(ctx, `UPDATE outpost_items SET files_deleted_at = ? WHERE number = ?`, deletedAt, n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
