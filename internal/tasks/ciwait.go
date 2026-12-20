package tasks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The states of a CI wait.
const (
	WaitWaiting  = "waiting"
	WaitPassed   = "passed"
	WaitFailed   = "failed"
	WaitTimedOut = "timed_out"
	WaitReplaced = "replaced"
)

// CIWaitLimit is how long a CI wait waits for a result; Options.IdleScale
// scales it, its message keeps its minutes.
const CIWaitLimit = 60 * time.Minute

// MsgRefRequired is the refusal of a CI wait without a ref.
const MsgRefRequired = "ref is required"

// msgRefNotFound is the refusal of a ref the hub does not know.
func msgRefNotFound(ref string) string { return "ref " + ref + " not found" }

// CIWait is a CI wait as the API answers it.
type CIWait struct {
	ID        int64  `json:"id"`
	Ref       string `json:"ref"`
	SHA       string `json:"sha"`
	State     string `json:"state"`
	StartedAt string `json:"started_at"`
}

// sha7 is a commit id's first seven characters.
func sha7(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// ciSource is the workspace whose ref a CI wait of task t reads: on
// Parley the task's fork <slug>--t<n>, when it has one; elsewhere the
// hub's own repository ("").
func ciSource(t *task, ws workspaces.Session) string {
	if ws.Hub == hub.KindParley && t.forkURL != "" {
		return fmt.Sprintf("%s--t%d", ws.Spec.Repo, t.number)
	}
	return ""
}

// hubOf opens the hub of task t's workspace.
func (r *Runner) hubOf(ctx context.Context, t *task) (hub.Hub, workspaces.Session, error) {
	ws, err := workspaces.ForSession(ctx, r.db, r.vault, t.workspaceID)
	if err != nil {
		return nil, ws, err
	}
	hb, err := r.openHub(ws.Spec)
	return hb, ws, err
}

// startCIWait serves POST /tasks/:n/ci-waits: the task's owner, or its
// agent, waits for the CI of the commit a ref points at on the workspace's
// hub. In this order, before anything is stored: a body without a ref
// answers 400 MsgRefRequired, a hub without CI 409 with its capability
// error, a hub that does not answer 503 with its error, and a ref it does
// not know 400 "ref <ref> not found".
func (h *Handlers) startCIWait(c echo.Context) error {
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	ref, _, ok := text(fields, "ref")
	if !ok || strings.TrimSpace(ref) == "" {
		return bad(MsgRefRequired)
	}
	if t.archivedAt.Valid {
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	}
	ctx := c.Request().Context()
	hb, ws, err := h.Runner.hubOf(ctx, t)
	if err != nil {
		return err
	}
	if capability := hb.Capabilities()[hub.CapCI]; !capability.Available {
		return echo.NewHTTPError(http.StatusConflict, (&hub.CapabilityError{Name: hub.CapCI, Reason: capability.Reason}).Error())
	}
	sha, err := hb.ResolveRef(ctx, ciSource(t, ws), ref)
	switch {
	case errors.Is(err, hub.ErrUnreachable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, hub.ErrRefNotFound):
		return bad(msgRefNotFound(ref))
	case errors.Is(err, hub.ErrCapability):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case err != nil:
		return echo.NewHTTPError(http.StatusBadGateway, err.Error())
	}
	w, err := h.Runner.insertWait(ctx, t.number, ref, sha, h.Runner.now())
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, w)
}

// insertWait stores a waiting CI wait of task n for the ref at sha,
// started at.
func (r *Runner) insertWait(ctx context.Context, n int64, ref, sha string, at time.Time) (CIWait, error) {
	w := CIWait{Ref: ref, SHA: sha, State: WaitWaiting, StartedAt: format(at)}
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO outpost_ci_waits (task_number, ref, sha, state, started_at) VALUES (?, ?, ?, ?, ?)`,
		n, w.Ref, w.SHA, w.State, w.StartedAt)
	if err != nil {
		return w, fmt.Errorf("storing the CI wait: %w", err)
	}
	w.ID, err = res.LastInsertId()
	return w, err
}

// RunCIPoll polls the hub of every waiting CI wait, oldest first, at
// Options.Now: a ref whose head moved replaces its wait with one on the
// new head, started now, and the notice "a newer push replaced the wait
// for <old sha7>"; a commit whose checks all completed ends its wait
// passed or failed and sends the result; a wait without one after
// CIWaitLimit (scaled) times out and sends that. The messages go through
// SendSystem with the reason "a CI result", waking an asleep task. A hub
// that does not answer leaves the wait for the next poll.
func (r *Runner) RunCIPoll(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, task_number, ref, sha, started_at FROM outpost_ci_waits WHERE state = ? ORDER BY id`, WaitWaiting)
	if err != nil {
		return err
	}
	type waiting struct {
		CIWait
		task int64
	}
	var list []waiting
	for rows.Next() {
		var w waiting
		if err := rows.Scan(&w.ID, &w.task, &w.Ref, &w.SHA, &w.StartedAt); err != nil {
			rows.Close()
			return err
		}
		list = append(list, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, w := range list {
		if err := r.pollWait(ctx, w.task, w.CIWait); err != nil {
			if errors.Is(err, errStopping) {
				return err
			}
			errs = append(errs, fmt.Errorf("the CI wait %d of task %d: %w", w.ID, w.task, err))
		}
	}
	return errors.Join(errs...)
}

// pollWait polls one CI wait of task n.
func (r *Runner) pollWait(ctx context.Context, n int64, w CIWait) error {
	now := r.now()
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return err
	}
	if t.archivedAt.Valid {
		return nil
	}
	started, err := time.Parse(audit.TimeLayout, w.StartedAt)
	if err != nil {
		return err
	}
	hb, ws, err := r.hubOf(ctx, t)
	if err != nil {
		return err
	}
	source := ciSource(t, ws)
	head, err := hb.ResolveRef(ctx, source, w.Ref)
	switch {
	case err == nil && head != w.SHA:
		return r.replaceWait(ctx, t, w, head, now)
	case err != nil && !errors.Is(err, hub.ErrRefNotFound):
		// The commit's CI may still be read when its ref is gone.
		return r.unanswered(ctx, t, w, started, now, err)
	}
	res, err := hb.CIStatus(ctx, hub.CIRef{SourceWorkspace: source, Ref: w.Ref, SHA: w.SHA})
	if err != nil {
		return r.unanswered(ctx, t, w, started, now, err)
	}
	if res.State == hub.CIPassed || res.State == hub.CIFailed {
		checks := slices.Clone(res.Checks)
		slices.SortStableFunc(checks, func(a, b hub.CICheck) int { return strings.Compare(a.Name, b.Name) })
		lines := []string{fmt.Sprintf("CI for %s at %s: %s", w.Ref, sha7(w.SHA), res.State)}
		for _, c := range checks {
			lines = append(lines, c.Name+": "+c.Conclusion)
		}
		return r.endWait(ctx, t, w, res.State, strings.Join(lines, "\n"), now)
	}
	return r.timeOutWait(ctx, t, w, started, now)
}

// timeOutWait ends the wait timed out once CIWaitLimit (scaled) passed
// since it started, and leaves it waiting before.
func (r *Runner) timeOutWait(ctx context.Context, t *task, w CIWait, started, now time.Time) error {
	if now.Sub(started) < r.scaled(CIWaitLimit) {
		return nil
	}
	msg := fmt.Sprintf("No CI result for %s at %s after %d minutes", w.Ref, sha7(w.SHA), int(CIWaitLimit/time.Minute))
	return r.endWait(ctx, t, w, WaitTimedOut, msg, now)
}

// unanswered handles a poll the hub answered with err: the wait times
// out once its limit is past, whatever the error; before that a hub that
// does not answer is asked again at the next poll, and any other error is
// answered, to be logged.
func (r *Runner) unanswered(ctx context.Context, t *task, w CIWait, started, now time.Time, err error) error {
	if now.Sub(started) >= r.scaled(CIWaitLimit) {
		return r.timeOutWait(ctx, t, w, started, now)
	}
	if errors.Is(err, hub.ErrUnreachable) {
		return nil
	}
	return err
}

// endWait sets the waiting wait's state, then sends the message to the
// task; a wait another poll ended is left alone.
func (r *Runner) endWait(ctx context.Context, t *task, w CIWait, state, msg string, now time.Time) error {
	var ended bool
	err := r.write(func() error {
		res, err := r.db.ExecContext(ctx, `UPDATE outpost_ci_waits SET state = ?, finished_at = ? WHERE id = ? AND state = ?`,
			state, format(now), w.ID, WaitWaiting)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		ended = changed > 0
		return err
	})
	if err != nil || !ended {
		return err
	}
	return r.SendSystem(ctx, t.number, msg, "a CI result")
}

// replaceWait replaces the wait, whose ref moved to head, with a wait on
// head started now, and appends the notice.
func (r *Runner) replaceWait(ctx context.Context, t *task, w CIWait, head string, now time.Time) error {
	var replaced bool
	err := r.write(func() error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(ctx, `UPDATE outpost_ci_waits SET state = ?, finished_at = ? WHERE id = ? AND state = ?`,
			WaitReplaced, format(now), w.ID, WaitWaiting)
		if err != nil {
			return err
		}
		if changed, err := res.RowsAffected(); err != nil || changed == 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO outpost_ci_waits (task_number, ref, sha, state, started_at) VALUES (?, ?, ?, ?, ?)`,
			t.number, w.Ref, head, WaitWaiting, format(now)); err != nil {
			return err
		}
		replaced = true
		return tx.Commit()
	})
	if err != nil || !replaced {
		return err
	}
	r.notice(ctx, t, "a newer push replaced the wait for "+sha7(w.SHA))
	return nil
}
