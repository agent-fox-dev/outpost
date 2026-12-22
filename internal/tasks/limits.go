package tasks

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/events"
)

// MsgNotFailed is the refusal of a retry of a task that has not failed.
const MsgNotFailed = "task is not failed"

// errNotFailed is the error of a retry of a task that has not failed.
var errNotFailed = errors.New(MsgNotFailed)

// awake are the states of a task whose container runs, or is being
// started.
const awake = `'` + StateStarting + `', '` + StateWorking + `', '` + StateIdle + `'`

// Admit has queued task n admitted to the awake limit and answers its
// state: under the runner's admission lock, while fewer tasks than
// Options.MaxAwake are starting, working or idle, the queued tasks are set
// starting, the lowest number first, and each one's start is launched in a
// goroutine of its own. Task n stays queued when the tasks before it took
// the free places.
func (r *Runner) Admit(ctx context.Context, n int64) (string, error) {
	ctx = context.WithoutCancel(ctx)
	r.admitMu.Lock()
	defer r.admitMu.Unlock()
	if err := r.admitQueued(ctx); err != nil {
		return "", err
	}
	var state string
	err := r.db.QueryRowContext(ctx, `SELECT state FROM outpost_tasks WHERE number = ?`, n).Scan(&state)
	return state, err
}

// Unoffer queues the offered task n in tx, once accepted, and reports
// whether it was offered; AdmitQueued admits it after the commit.
func Unoffer(ctx context.Context, tx *sql.Tx, n int64) (bool, error) {
	return setState(ctx, tx, n, StateQueued, "", StateOffered)
}

// AdmitQueued admits the queued tasks through the runner ctx carries.
func AdmitQueued(ctx context.Context) {
	if r := runnerOf(ctx); r != nil {
		r.admitWaiting(ctx)
	}
}

// ArchiveOffered archives task n, while it is still offered, through the
// runner ctx carries, the notice in its transcript first; a task no longer
// offered is left as it is.
func ArchiveOffered(ctx context.Context, n int64, notice string) error {
	r := runnerOf(ctx)
	if r == nil {
		return errNoRunner
	}
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	t, err := loadTask(ctx, r.db, n)
	if err != nil || t.archivedAt.Valid || t.state != StateOffered {
		unlock()
		return err
	}
	r.notice(ctx, t, notice)
	unlock()
	return r.Archive(ctx, n)
}

// Notice appends a notice holding text to task n's transcript, through
// the runner ctx carries.
func Notice(ctx context.Context, n int64, text string) error {
	r := runnerOf(ctx)
	if r == nil {
		return errNoRunner
	}
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	defer unlock()
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return err
	}
	r.notice(ctx, t, text)
	return nil
}

// admitWaiting admits the queued tasks to the places free under the awake
// limit, the lowest number first; it is called whenever a task stops being
// awake.
func (r *Runner) admitWaiting(ctx context.Context) {
	r.admitMu.Lock()
	defer r.admitMu.Unlock()
	if err := r.admitQueued(context.WithoutCancel(ctx)); err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("admitting queued tasks", "error", err)
	}
}

// admitQueued sets queued tasks starting, the lowest number first, while
// fewer than Options.MaxAwake tasks are awake, and launches their starts;
// r.admitMu is held.
func (r *Runner) admitQueued(ctx context.Context) error {
	var started []int64
	err := r.write(func() error {
		var count int
		if err := r.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM outpost_tasks WHERE state IN (`+awake+`) AND archived_at IS NULL`).Scan(&count); err != nil {
			return err
		}
		free := r.opts.MaxAwake - count
		if free <= 0 {
			return nil
		}
		rows, err := r.db.QueryContext(ctx,
			`SELECT number FROM outpost_tasks WHERE state = ? AND archived_at IS NULL ORDER BY number LIMIT ?`,
			StateQueued, free)
		if err != nil {
			return err
		}
		var waiting []int64
		for rows.Next() {
			var n int64
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			waiting = append(waiting, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, n := range waiting {
			var changed bool
			err := events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
				var err error
				changed, err = setState(ctx, tx, n, StateStarting, "", StateQueued)
				return err
			})
			if err != nil {
				return err
			}
			if changed {
				started = append(started, n)
			}
		}
		return nil
	})
	for _, n := range started {
		r.launch(n)
	}
	return err
}

// Retry starts failed task n's session again: the task is queued, its
// failure cleared, and it is admitted to the awake limit, so that its
// start, which removes any container of the task first, runs on its
// volume once a place is free. A task that is archived answers
// errArchived, one that has not failed errNotFailed.
func (r *Runner) Retry(ctx context.Context, n int64) error {
	ctx = context.WithoutCancel(ctx)
	r.admitMu.Lock()
	defer r.admitMu.Unlock()
	err := r.write(func() error {
		t, err := loadTask(ctx, r.db, n)
		switch {
		case err != nil:
			return err
		case t.archivedAt.Valid:
			return errArchived
		case t.state != StateFailed:
			return errNotFailed
		}
		var changed bool
		err = events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			var err error
			changed, err = setState(ctx, tx, n, StateQueued, "", StateFailed)
			return err
		})
		if err != nil {
			return err
		}
		if !changed {
			return errNotFailed
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The failed session's tokens end; the start issues the new one's.
	r.revoke(ctx, n)
	return r.admitQueued(ctx)
}

// retry serves POST /tasks/:n/retry: a failed task's session starts again
// on its volume, 202.
func (h *Handlers) retry(c echo.Context) error {
	t, err := h.at(c, RoleOwner)
	if err != nil {
		return err
	}
	err = h.Runner.Retry(c.Request().Context(), t.number)
	switch {
	case errors.Is(err, errArchived), errors.Is(err, errNotFailed):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, errNoTask):
		return echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
	case err != nil:
		return err
	}
	return c.NoContent(http.StatusAccepted)
}
