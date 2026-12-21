package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// StateArchived is the state of an archived task.
const StateArchived = "archived"

// VolumeRetention is how long the volume of an archived task is kept.
const VolumeRetention = 30 * 24 * time.Hour

// Archive archives task n: under the task's lock it sets the task archived
// with archived_at, cancels its queued messages and its scheduled
// check-ins, and cancels the start
// running for it; then, once that start has ended, it stops the agent,
// marked expected, and removes the task's container. The volume stays.
// The task's place under the awake limit goes to the oldest queued task.
// An archived task answers errArchived.
func (r *Runner) Archive(ctx context.Context, n int64) error {
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		unlock()
		return err
	}
	if t.archivedAt.Valid {
		unlock()
		return errArchived
	}
	err = r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			var from string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM outpost_tasks WHERE id = ?`, t.id).Scan(&from); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET state = ?, archived_at = ? WHERE id = ?`,
				StateArchived, now(), t.id); err != nil {
				return err
			}
			list, err := queuedIn(ctx, tx, t.id)
			if err != nil {
				return err
			}
			for _, id := range list {
				if _, err := tx.ExecContext(ctx, `UPDATE outpost_messages SET state = ? WHERE id = ?`, MessageCancelled, id); err != nil {
					return err
				}
				if err := publishMessage(ctx, tx, t.number, t.ownerID, id, MessageCancelled); err != nil {
					return err
				}
			}
			// Its check-ins are never delivered.
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_checkins SET state = ? WHERE task_number = ? AND state = ?`,
				CheckinCancelled, t.number, CheckinScheduled); err != nil {
				return err
			}
			if err := runArchiveHooks(ctx, tx, t.number); err != nil {
				return err
			}
			_, err = events.Publish(ctx, tx, events.Task(events.TaskArchived, t.number, t.ownerID,
				map[string]any{"number": t.number, "from": from}))
			return err
		})
	})
	var done chan struct{}
	if err == nil {
		r.ended(ctx, n, EndTask)
		r.revoke(ctx, n)
		r.mu.Lock()
		if s, ok := r.sessions[n]; ok && s.cancel != nil {
			s.cancel()
			done = s.done
		}
		r.mu.Unlock()
	}
	unlock()
	if err != nil {
		return err
	}

	// The cancelled start ends at its next step; a start that had already
	// begun its container removes it itself.
	if done != nil {
		wait := time.NewTimer(stopTimeout)
		select {
		case <-done:
		case <-wait.C:
			r.log.Warn("the start of an archived task did not end", "task", n)
		}
		wait.Stop()
		// A start that issued its token after the revocation above has
		// ended now: its token goes too.
		r.revoke(ctx, n)
	}
	r.stopAgent(n)
	// The session, and the secrets it was given with it, go too.
	r.mu.Lock()
	if s, ok := r.sessions[n]; ok && s.run == nil {
		delete(r.sessions, n)
	}
	r.mu.Unlock()
	if t, err = loadTask(ctx, r.db, n); err == nil && t.containerID != "" {
		r.snapshotDiff(ctx, t)
		rctx, cancel := context.WithTimeout(ctx, stopTimeout)
		if err := r.engine().Remove(rctx, t.containerID); err != nil {
			r.log.Warn("removing the container of an archived task", "task", n, "error", err)
		}
		cancel()
	}
	r.admitWaiting(ctx)
	return nil
}

// queuedIn reads the ids of the messages queued for the task in tx, oldest
// first.
func queuedIn(ctx context.Context, tx *sql.Tx, taskID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM outpost_messages WHERE task_id = ? AND state = ? ORDER BY ahead DESC, created_at, rowid`, taskID, MessageQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// archive serves POST /tasks/:n/archive: 200 with the task archived.
func (h *Handlers) archive(c echo.Context) error {
	t, err := h.at(c, RoleOwner)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	err = h.Runner.Archive(ctx, t.number)
	switch {
	case errors.Is(err, errArchived):
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	case errors.Is(err, errNoTask):
		return echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
	case err != nil:
		return err
	}
	if t, err = loadTask(ctx, h.DB.SqlDB, t.number); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, h.viewFor(c, t))
}

// SweepVolumes deletes the volume of every task archived more than
// VolumeRetention before now whose files are not deleted yet, and sets the
// task's files_deleted_at; the task and its transcript stay. A volume that
// does not exist counts as deleted. A volume the engine fails to delete is
// left for the next sweep, and its error joined into the answer.
func SweepVolumes(ctx context.Context, db *sql.DB, eng engine.Engine, now time.Time) error {
	cutoff := now.Add(-VolumeRetention).UTC().Format(audit.TimeLayout)
	rows, err := db.QueryContext(ctx,
		`SELECT id, number FROM outpost_tasks
		 WHERE archived_at IS NOT NULL AND archived_at < ? AND files_deleted_at IS NULL ORDER BY number`, cutoff)
	if err != nil {
		return fmt.Errorf("listing the tasks archived before %s: %w", cutoff, err)
	}
	type swept struct {
		id     string
		number int64
	}
	var due []swept
	for rows.Next() {
		var s swept
		if err := rows.Scan(&s.id, &s.number); err != nil {
			rows.Close()
			return err
		}
		due = append(due, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	deletedAt := now.UTC().Format(audit.TimeLayout)
	for _, s := range due {
		if err := RemoveVolume(ctx, eng, ContainerName(s.number)); err != nil {
			errs = append(errs, fmt.Errorf("deleting the volume of task %d: %w", s.number, err))
			continue
		}
		if _, err := db.ExecContext(ctx, `UPDATE outpost_tasks SET files_deleted_at = ? WHERE id = ?`, deletedAt, s.id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoveVolume removes the named volume. The engine's interface cannot
// tell a missing volume from one it failed to remove, so after a failed
// removal the volume is ensured: one the engine had to create did not
// exist, and goes again.
func RemoveVolume(ctx context.Context, eng engine.Engine, name string) error {
	err := eng.RemoveVolume(ctx, name)
	if err == nil || errors.Is(err, engine.ErrUnreachable) {
		return err
	}
	if created, eerr := eng.EnsureVolume(ctx, name); eerr != nil || !created {
		return err
	}
	return eng.RemoveVolume(ctx, name)
}

// Sweep deletes what is kept no longer at now, as SweepVolumes does.
type Sweep func(ctx context.Context, db *sql.DB, eng engine.Engine, now time.Time) error

// StartSweeper runs SweepVolumes, and then every sweep of also, at the
// time now gives every interval, until ctx ends or stop is called. stop
// waits for a running sweep to finish and may be called more than once.
// An interval that is not positive is SweepEvery.
func StartSweeper(ctx context.Context, db *sql.DB, eng engine.Engine, every time.Duration, now func() time.Time, also ...Sweep) (stop func()) {
	if every <= 0 {
		every = SweepEvery
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				at := now()
				if err := SweepVolumes(ctx, db, eng, at); err != nil && ctx.Err() == nil {
					slog.Warn("deleting the volumes of tasks archived long ago", "error", err)
				}
				for _, sweep := range also {
					if err := sweep(ctx, db, eng, at); err != nil && ctx.Err() == nil {
						slog.Warn("deleting volumes kept no longer", "error", err)
					}
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}
