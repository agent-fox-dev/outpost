package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// StateAsleep is the state of a task whose container was removed for
// idleness; its volume, and with it its files, branch and agent session,
// stays.
const StateAsleep = "asleep"

// ClientIdle is how long no client may have acted on an idle task before
// it sleeps.
const ClientIdle = 15 * time.Minute

// idleTimeouts are the idle timeouts a task may have, in minutes; a new
// task's is 5.
var idleTimeouts = []int{5, 10, 15, 30}

// AuthorOutpost is the author of the messages Outpost sends a task itself:
// a check-in and a CI result.
const AuthorOutpost = "outpost"

// errNoRunner is the error of a package function given a context that
// carries no runner.
var errNoRunner = errors.New("the context carries no task runner")

// now answers the time of the task rules, in UTC.
func (r *Runner) now() time.Time { return r.opts.Now().UTC() }

// stamp answers now as the database keeps it.
func (r *Runner) stamp() string { return r.now().Format(audit.TimeLayout) }

// scaled answers d multiplied by Options.IdleScale.
func (r *Runner) scaled(d time.Duration) time.Duration {
	return time.Duration(float64(d) * r.opts.IdleScale)
}

// sleeper is an idle task as the sleep check reads it.
type sleeper struct {
	number           int64
	idleTimeoutM     int
	lastTurn, client time.Time
}

// readSleepers reads the idle tasks that are not archived, with query's
// condition added.
func (r *Runner) readSleepers(ctx context.Context, cond string, args ...any) ([]sleeper, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT number, idle_timeout_m, COALESCE(last_turn_end_at, created_at), COALESCE(last_client_at, created_at)
		   FROM outpost_tasks WHERE state = ? AND archived_at IS NULL`+cond+` ORDER BY number`,
		append([]any{StateIdle}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sleeper
	for rows.Next() {
		var s sleeper
		var turn, client string
		if err := rows.Scan(&s.number, &s.idleTimeoutM, &turn, &client); err != nil {
			return nil, err
		}
		if s.lastTurn, err = time.Parse(audit.TimeLayout, turn); err != nil {
			return nil, fmt.Errorf("task %d: last_turn_end_at %q: %w", s.number, turn, err)
		}
		if s.client, err = time.Parse(audit.TimeLayout, client); err != nil {
			return nil, fmt.Errorf("task %d: last_client_at %q: %w", s.number, client, err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// sleepy reports whether the idle task s may sleep at now: its last turn
// ended its idle timeout ago, no client acted for ClientIdle, no hold is
// open on it and no script of it runs. Both durations are scaled.
func (r *Runner) sleepy(s sleeper, now time.Time) bool {
	return r.Holds(s.number) == 0 && r.ScriptsRunning(s.number) == 0 &&
		now.Sub(s.lastTurn) >= r.scaled(time.Duration(s.idleTimeoutM)*time.Minute) &&
		now.Sub(s.client) >= r.scaled(ClientIdle)
}

// RunSleepCheck puts to sleep every idle task that meets the rule of
// sleepy at Options.Now, the lowest number first, and then admits the
// queued tasks to the places they freed. A task that could not be put to
// sleep is logged and the check goes on.
func (r *Runner) RunSleepCheck(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	now := r.now()
	candidates, err := r.readSleepers(ctx, "")
	if err != nil {
		return err
	}
	slept := false
	var errs []error
	for _, s := range candidates {
		if !r.sleepy(s, now) {
			continue
		}
		ok, err := r.sleep(ctx, s.number, now)
		if err != nil {
			if errors.Is(err, errStopping) {
				return err
			}
			errs = append(errs, fmt.Errorf("task %d: %w", s.number, err))
		}
		slept = slept || ok
	}
	if slept {
		r.admitWaiting(ctx)
	}
	return errors.Join(errs...)
}

// sleep puts task n to sleep under its lock, once the rule still holds
// there: the agent's end is marked expected, its container is stopped and
// removed, its session's tokens are revoked, and it is set asleep with no
// container and the notice "asleep after <m> minutes idle".
func (r *Runner) sleep(ctx context.Context, n int64, now time.Time) (bool, error) {
	unlock := r.lock(n)
	defer unlock()
	list, err := r.readSleepers(ctx, ` AND number = ?`, n)
	if err != nil || len(list) == 0 || !r.sleepy(list[0], now) {
		return false, err
	}
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return false, err
	}
	r.ended(ctx, n, EndSession)
	r.stopAgent(n)
	r.snapshotDiff(ctx, t)
	if t.containerID != "" {
		rctx, cancel := context.WithTimeout(ctx, stopTimeout)
		err := r.engine().Remove(rctx, t.containerID)
		cancel()
		if err != nil {
			return false, fmt.Errorf("removing the container: %w", err)
		}
	}
	r.revoke(ctx, n)
	var changed bool
	err = r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			var err error
			if changed, err = setState(ctx, tx, n, StateAsleep, "", StateIdle); err != nil || !changed {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE outpost_tasks SET container_id = '' WHERE number = ?`, n)
			return err
		})
	})
	if err != nil || !changed {
		return false, err
	}
	r.notice(ctx, t, fmt.Sprintf("asleep after %d minutes idle", t.idleTimeoutM))
	return true, nil
}

// Hold keeps task n awake until the returned release is called, which may
// be called more than once: an open stream, terminal or preview request
// holds its task. Opening and releasing a hold are each a client action.
func (r *Runner) Hold(n int64) (release func()) {
	r.mu.Lock()
	r.holds[n]++
	r.mu.Unlock()
	r.touch(n)
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.holds[n]--; r.holds[n] <= 0 {
				delete(r.holds, n)
			}
			r.mu.Unlock()
			r.touch(n)
		})
	}
}

// Holds counts the holds open on task n.
func (r *Runner) Holds(n int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holds[n]
}

// ScriptsRunning counts the workspace scripts the runner runs for task n.
func (r *Runner) ScriptsRunning(n int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scripts[n]
}

// scriptStarted counts a script of task n running until the returned
// done is called.
func (r *Runner) scriptStarted(n int64) (done func()) {
	r.mu.Lock()
	r.scripts[n]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.scripts[n]--; r.scripts[n] <= 0 {
			delete(r.scripts, n)
		}
		r.mu.Unlock()
	}
}

// touch records a client action on task n at Options.Now.
func (r *Runner) touch(n int64) {
	r.touchBy(n, "")
}

// touchBy records a client action on task n at Options.Now when the task
// is owner's, or, with owner "", whosever it is.
func (r *Runner) touchBy(n int64, owner string) {
	query, args := `UPDATE outpost_tasks SET last_client_at = ? WHERE number = ?`, []any{r.stamp(), n}
	if owner != "" {
		query += ` AND owner_id = ?`
		args = append(args, owner)
	}
	if err := r.exec(context.Background(), query, args...); err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("recording a client action", "task", n, "error", err)
	}
}

// clientAction records a client action on the task :n names for every
// request to one of its routes made with a person's credential; a session
// token's request is the agent's, not a client's.
func (h *Handlers) clientAction(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if raw := c.Param("n"); raw != "" {
			if _, session := sessions.TaskOf(c); !session {
				// Only the owner's and the Drivers' requests are client
				// actions: a Watcher's reads do not keep the task awake.
				n, err := strconv.ParseInt(raw, 10, 64)
				me, merr := team.CallerID(c)
				if err == nil && merr == nil {
					if role, rerr := Role(c.Request().Context(), h.DB.SqlDB, n, me); rerr == nil && role >= RoleDriver {
						h.Runner.touchBy(n, "")
					}
				}
			}
		}
		return next(c)
	}
}

// patch serves PATCH /tasks/:n: its owner sets the task's idle timeout,
// idle_timeout_m, to 5, 10, 15 or 30 minutes, and its mode, which applies
// from the next turn; with owner, an Admin reassigns the task through
// Reassign. A session cannot change its own task's settings, nor its
// owner.
func (h *Handlers) patch(c echo.Context) error {
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	if _, owner := fields["owner"]; owner {
		// An Admin's reassign, which needs no role on the task.
		return h.reassign(c, fields)
	}
	t, err := h.at(c, RoleOwner)
	if err != nil {
		return err
	}
	if _, ok := sessions.TaskOf(c); ok {
		return echo.NewHTTPError(http.StatusForbidden, MsgSessionPatch)
	}
	m, mode := t.idleTimeoutM, t.mode
	raw, idle := fields["idle_timeout_m"]
	_, modeGiven := fields["mode"]
	if idle || !modeGiven {
		m = 0
		if json.Unmarshal(raw, &m) != nil || !validIdleTimeout(m) {
			return bad(MsgBadIdle)
		}
	}
	if modeGiven {
		if mode, err = readMode(fields, t.agent); err != nil {
			return err
		}
	}
	ctx := c.Request().Context()
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_tasks SET idle_timeout_m = ?, mode = ? WHERE id = ?`, m, mode, t.id); err != nil {
		return err
	}
	if t, err = loadTask(ctx, h.DB.SqlDB, t.number); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, h.viewFor(c, t))
}

// Reassign gives task n, whose owner left the team, to the member named by
// to, for the request's caller; internal/delegation sets it. Its error is
// the answer.
var Reassign func(c echo.Context, n int64, to string) error

// reassign serves PATCH /tasks/:n {owner}: a session is refused, anyone
// else goes to Reassign, and the task is answered as it is then.
func (h *Handlers) reassign(c echo.Context, fields map[string]json.RawMessage) error {
	if _, ok := sessions.TaskOf(c); ok {
		return echo.NewHTTPError(http.StatusForbidden, MsgNoSession)
	}
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
	}
	to, _, ok := text(fields, "owner")
	if !ok || to == "" {
		return bad(MsgBadOwner)
	}
	if Reassign == nil {
		return errors.New("no reassign: internal/delegation is not linked")
	}
	// Under the task's lock, so that no turn starts on the old owner's
	// account between the reassign's checks and its commit.
	unlock := h.Runner.lock(n)
	err = Reassign(c, n, to)
	unlock()
	if err != nil {
		return err
	}
	t, err := loadTask(c.Request().Context(), h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, h.viewFor(c, t))
}

// validIdleTimeout reports whether m is an idle timeout a task may have.
func validIdleTimeout(m int) bool {
	for _, v := range idleTimeouts {
		if m == v {
			return true
		}
	}
	return false
}

// Wake wakes task n for the reason when it is asleep: the task is queued
// with the reason and admitted to the awake limit like a new start; its
// start runs .agents/resume and the services, appends the notice
// "woken by <reason>" and delivers the queued messages. An awake task is
// left as it is; an archived or failed one answers errArchived or
// errFailed and nothing changes.
func (r *Runner) Wake(ctx context.Context, n int64, reason string) error {
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		unlock()
		return err
	}
	woke, err := r.wakeLocked(ctx, t, reason)
	unlock()
	if err != nil || !woke {
		return err
	}
	_, err = r.Admit(ctx, n)
	return err
}

// wakeLocked queues asleep task t with the reason of its wake, under its
// lock, and reports whether it did; the caller admits it.
func (r *Runner) wakeLocked(ctx context.Context, t *task, reason string) (bool, error) {
	switch {
	case t.archivedAt.Valid:
		return false, errArchived
	case t.state == StateFailed:
		return false, errFailed
	case t.state != StateAsleep:
		return false, nil
	}
	var changed bool
	err := r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			var err error
			if changed, err = setState(ctx, tx, t.number, StateQueued, "", StateAsleep); err != nil || !changed {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE outpost_tasks SET woken_by = ? WHERE id = ?`, reason, t.id)
			return err
		})
	})
	return changed, err
}

// SendSystem sends text to task n as a message of Outpost's own, authored
// AuthorOutpost, through Send: an archived task drops it.
func (r *Runner) SendSystem(ctx context.Context, n int64, text, reason string) error {
	if err := r.Send(ctx, n, AuthorOutpost, text, reason); err != nil && !errors.Is(err, errArchived) {
		return err
	}
	return nil
}

// Send sends text to task n as a queued message by the author, under the
// task's lock: an idle task takes it as its next turn, an asleep one is
// woken with the reason to take it, and a busy, queued or failed one keeps
// it queued. Its source follows the reason (sourceOf). An archived task
// answers errArchived and nothing is stored.
func (r *Runner) Send(ctx context.Context, n int64, author, text, reason string) error {
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	defer unlock()
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return err
	}
	if t.archivedAt.Valid {
		return errArchived
	}
	m := Message{ID: uuid.NewString(), Text: text, Mode: ModeQueue, State: MessageQueued, Author: author, CreatedAt: now(),
		Source: sourceOf(reason)}
	if err := r.storeMessage(ctx, t, m); err != nil {
		return err
	}
	switch t.state {
	case StateIdle:
		return r.advance(ctx, n, StateIdle)
	case StateAsleep:
		woke, err := r.wakeLocked(ctx, t, reason)
		if err != nil || !woke {
			return err
		}
		_, err = r.Admit(ctx, n)
		return err
	}
	return nil
}

// StartLoops runs the sleep check every Options.SleepCheckEvery, the
// check-ins every Options.CheckinTick and the CI poll every
// Options.CIPollEvery until Shutdown. The check-ins' loop first delivers
// those that fell due while the server was down, in the background: a
// delivery may start a turn, whose session waits for the server to listen,
// which it does only once the server's start has returned.
func (r *Runner) StartLoops() {
	r.every(r.opts.SleepCheckEvery, "the sleep check", nil, r.RunSleepCheck)
	r.every(r.opts.CheckinTick, "delivering the check-ins", func(ctx context.Context) {
		if err := r.RunCheckins(ctx); err != nil && !errors.Is(err, errStopping) {
			r.log.Warn("delivering the check-ins due while the server was down", "error", err)
		}
	}, r.RunCheckins)
	r.every(r.opts.CIPollEvery, "polling CI", nil, r.RunCIPoll)
}

// every runs first, unless nil, then fn every interval, with a context
// carrying the runner, until Shutdown; a failure of fn is logged.
func (r *Runner) every(interval time.Duration, what string, first func(ctx context.Context), fn func(ctx context.Context) error) {
	_ = r.goTask(func(base context.Context) {
		ctx := WithRunner(base, r)
		if first != nil {
			first(ctx)
		}
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := fn(ctx); err != nil && !errors.Is(err, errStopping) {
					r.log.Warn(what, "error", err)
				}
			}
		}
	})
}

type runnerKey struct{}

// WithRunner returns ctx carrying the runner, which the package functions
// Wake, SendSystem and Hold act through. The server gives it to every
// request's context and to its loops', so that two servers in one process
// keep their own.
func WithRunner(ctx context.Context, r *Runner) context.Context {
	return context.WithValue(ctx, runnerKey{}, r)
}

// runnerOf is the runner ctx carries, nil when none.
func runnerOf(ctx context.Context) *Runner {
	r, _ := ctx.Value(runnerKey{}).(*Runner)
	return r
}

// Middleware gives every request's context the runner and the server's
// clock (clock.From).
func (r *Runner) Middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		req := c.Request()
		c.SetRequest(req.WithContext(WithRunner(clock.With(req.Context(), r.opts.Now), r)))
		return next(c)
	}
}

// Wake wakes task n through the runner ctx carries (Runner.Wake).
func Wake(ctx context.Context, n int64, reason string) error {
	r := runnerOf(ctx)
	if r == nil {
		return errNoRunner
	}
	return r.Wake(ctx, n, reason)
}

// Send sends the author's message to task n through the runner ctx
// carries (Runner.Send).
func Send(ctx context.Context, n int64, author, text, reason string) error {
	r := runnerOf(ctx)
	if r == nil {
		return errNoRunner
	}
	return r.Send(ctx, n, author, text, reason)
}

// SendSystem sends Outpost's message to task n through the runner ctx
// carries (Runner.SendSystem).
func SendSystem(ctx context.Context, n int64, text, reason string) error {
	r := runnerOf(ctx)
	if r == nil {
		return errNoRunner
	}
	return r.SendSystem(ctx, n, text, reason)
}

// Hold holds task n awake through the runner ctx carries (Runner.Hold);
// without one it holds nothing.
func Hold(ctx context.Context, n int64) (release func()) {
	r := runnerOf(ctx)
	if r == nil {
		return func() {}
	}
	return r.Hold(n)
}

func init() {
	// The owner's or a Driver's open stream of a task holds it awake; the
	// agent's, with its session token, does not.
	events.OnTaskStream(func(ctx context.Context, userID string, n int64, session bool) func() {
		if session {
			return nil
		}
		// A Watcher's stream does not: a forgotten tab must not hold it.
		if r := runnerOf(ctx); r != nil {
			if role, err := Role(ctx, r.db, n, userID); err != nil || role < RoleDriver {
				return nil
			}
		}
		return Hold(ctx, n)
	})
}
