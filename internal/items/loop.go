package items

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// Step is a step of an item's work that one session carries out.
type Step string

// The steps of planning an item; later packages add theirs.
const (
	StepPlanner    Step = "planner"
	StepReviewer   Step = "reviewer"
	StepRevision   Step = "revision"
	StepActivation Step = "activation"
)

// stepStates are the states an item may be in for each step to run.
var stepStates = map[Step][]string{
	StepPlanner:    {StatePlanning},
	StepReviewer:   {StatePlanning},
	StepRevision:   {StatePlanning},
	StepActivation: {StatePlanning},
}

// allows reports whether an item in the state may run the step.
func allows(state string, step Step) bool {
	for _, s := range stepStates[step] {
		if s == state {
			return true
		}
	}
	return false
}

// Due answers the step the loop starts next for the item: its step due,
// when it has no hold, its state allows the step and no session of it
// runs. A ready item's implementer is made due by the loop once its
// dependencies are finished (startReady), and every later step of
// implementing and reviewing by the step before it.
func Due(it Item) (Step, bool) {
	if it.StepDue == "" || it.Hold != "" || it.Running || !allows(it.State, it.StepDue) {
		return "", false
	}
	return it.StepDue, true
}

// ItemTick is how often the item loop looks for due steps by default.
const ItemTick = 5 * time.Second

// stopTimeout bounds removing a session's container.
const stopTimeout = 30 * time.Second

// Options configure the item handlers and their loop.
type Options struct {
	// ItemTick is how often the loop starts the due steps; zero means
	// ItemTick, and a negative one runs no loop, leaving the due steps to
	// RunOnce and StartSession.
	ItemTick time.Duration
	// Now is the server's clock; nil means time.Now.
	Now func() time.Time
	// Context wraps the context of the loop's work, as the server gives
	// it the task runner; nil leaves it.
	Context func(context.Context) context.Context
	// Logger is the server's logger; nil means slog.Default().
	Logger *slog.Logger
	// CPUs, MemoryMB and Network are those of a session's container, as
	// a task's.
	CPUs     float64
	MemoryMB int
	Network  string
	// ProxyCA is the egress proxy's CA, which every session trusts, and
	// CABundlePaths the paths of an image's CA bundle, as a task's.
	ProxyCA       []byte
	CABundlePaths []string
	// EgressPort is the egress proxy's port and SessionURL the server's
	// URL as sessions reach it; with no EgressPort a session gets no
	// proxy.
	EgressPort func() string
	SessionURL func() string
	// GateTimeout bounds the gate of a version; zero means GateTimeout.
	GateTimeout time.Duration
}

// Handlers serves the item routes and runs the items' sessions.
type Handlers struct {
	DB      *apikit.DB
	Vault   *vault.Vault
	Engine  engine.Engine
	OpenHub func(hub.Spec) (hub.Hub, error)
	TeamID  string
	Options Options

	mu sync.Mutex
	// sessions are the sessions running, by item.
	sessions map[int64]*running
	// starting are the items whose session the loop is starting.
	starting map[int64]bool
	// probeFailed are the items whose dependency probe failed, with the
	// head it read and when.
	probeFailed map[int64]probeFailure
	// landing are the workspaces whose landing pass runs, with what
	// cancels it.
	landing map[string]context.CancelFunc
	closed  bool
	wg      sync.WaitGroup
	wake    chan struct{}
	stop    chan struct{}
}

// running is a session that runs: cancel ends it, and its agent's turn
// runs on the account, once known.
type running struct {
	cancel      context.CancelFunc
	accountID   string
	accountKind string
}

func (h *Handlers) log() *slog.Logger {
	if h.Options.Logger != nil {
		return h.Options.Logger
	}
	return slog.Default()
}

func (h *Handlers) engine() engine.Engine {
	if h.Engine == nil {
		return engine.Unavailable
	}
	return h.Engine
}

// context is a context of the loop: the server's clock and no deadline.
func (h *Handlers) context() context.Context {
	ctx := clock.With(context.Background(), h.Options.Now)
	if h.Options.Context != nil {
		ctx = h.Options.Context(ctx)
	}
	return ctx
}

// StartLoop starts the loop, which starts the due steps every ItemTick
// and whenever Wake is called, until Stop.
func (h *Handlers) StartLoop() {
	h.mu.Lock()
	if h.stop != nil || h.closed || h.Options.ItemTick < 0 {
		h.mu.Unlock()
		return
	}
	h.stop, h.wake = make(chan struct{}), make(chan struct{}, 1)
	stop, wake := h.stop, h.wake
	h.wg.Add(1)
	h.mu.Unlock()
	tick := h.Options.ItemTick
	if tick <= 0 {
		tick = ItemTick
	}
	go func() {
		defer h.wg.Done()
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			case <-wake:
			}
			h.RunOnce(h.context())
		}
	}()
}

// Wake has the loop look for due steps now.
func (h *Handlers) Wake() {
	h.mu.Lock()
	wake := h.wake
	h.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Stop stops the loop, the sessions running and the landing passes, and
// waits for them until ctx ends.
func (h *Handlers) Stop(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	if h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
	for _, r := range h.sessions {
		r.cancel()
	}
	for _, cancel := range h.landing {
		cancel()
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RunOnce starts the implementer of each ready item whose dependencies
// are finished, then the landing pass of each workspace, then the session
// of each item whose step is due, each in a goroutine of its own; on a
// red workspace only its repair item starts.
func (h *Handlers) RunOnce(ctx context.Context) {
	h.startReady(ctx)
	h.landPass(ctx, false)
	// On a red workspace only a repair item's sessions start, and repair
	// items start first.
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT i.number FROM outpost_items i JOIN outpost_workspaces w ON w.id = i.workspace_id
		WHERE i.step_due <> '' AND i.hold = '' AND i.state NOT IN ('done', 'abandoned')
		AND (w.state <> 'red' OR i.repair_of IS NOT NULL) ORDER BY i.repair_of IS NULL, i.number`)
	if err != nil {
		h.log().Warn("items: reading the due steps", "error", err)
		return
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			h.log().Warn("items: reading the due steps", "error", err)
			continue
		}
		numbers = append(numbers, n)
	}
	if err := rows.Err(); err != nil {
		h.log().Warn("items: reading the due steps", "error", err)
	}
	rows.Close()
	for _, n := range numbers {
		it, err := Load(ctx, h.DB.SqlDB, n)
		if err != nil {
			continue
		}
		step, ok := Due(it)
		if !ok {
			continue
		}
		if step == StepGate && h.awaitHubVersion(ctx, it) {
			continue
		}
		if steps[step].turn != nil {
			// A step whose session runs an agent runs it on the owner's
			// account; without one, the item waits.
			has, err := h.hasAccount(ctx, it.OwnerID)
			if err != nil {
				h.log().Warn("items: reading an owner's account", "item", n, "error", err)
				continue
			}
			if !has {
				if err := h.waits(ctx, n); err != nil {
					h.log().Warn("items: noting that planning waits", "item", n, "error", err)
				}
				continue
			}
		}
		h.launch(ctx, n, step)
	}
}

// launch starts item n's session of the step in a goroutine, unless one
// is starting already.
func (h *Handlers) launch(ctx context.Context, n int64, step Step) {
	h.mu.Lock()
	if h.closed || h.starting[n] {
		h.mu.Unlock()
		return
	}
	if h.starting == nil {
		h.starting = map[int64]bool{}
	}
	h.starting[n] = true
	h.wg.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.wg.Done()
		defer func() {
			h.mu.Lock()
			delete(h.starting, n)
			h.mu.Unlock()
		}()
		if err := h.StartSession(context.WithoutCancel(ctx), n, step); err != nil {
			h.log().Warn("items: a session", "item", n, "step", step, "error", err)
		}
	}()
}

// stopSession ends item n's running sessions: their contexts are
// cancelled, their containers removed and their rows marked failed.
func (h *Handlers) stopSession(n int64) {
	h.mu.Lock()
	if r := h.sessions[n]; r != nil {
		r.cancel()
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(h.context(), stopTimeout)
	defer cancel()
	h.failRunning(ctx, `item_number = ?`, n)
}

// failRunning marks the running sessions the condition selects failed and
// removes their containers.
func (h *Handlers) failRunning(ctx context.Context, cond string, args ...any) {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT id, container_id FROM outpost_item_sessions WHERE state = 'running' AND `+cond, args...)
	if err != nil {
		h.log().Warn("items: reading the running sessions", "error", err)
		return
	}
	type row struct{ id, container string }
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.container); err != nil {
			h.log().Warn("items: reading the running sessions", "error", err)
			continue
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		h.log().Warn("items: reading the running sessions", "error", err)
	}
	rows.Close()
	now := format(clock.From(ctx)())
	for _, r := range found {
		if r.container != "" {
			if err := h.engine().Remove(ctx, r.container); err != nil {
				h.log().Warn("items: removing a session's container", "container", r.container, "error", err)
			}
		}
		if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_sessions SET state = 'failed', ended_at = ? WHERE id = ? AND state = 'running'`,
			now, r.id); err != nil {
			h.log().Warn("items: ending a session", "session", r.id, "error", err)
		}
	}
}

// RecoverAtStart marks failed the sessions a stopped server left running
// and removes their containers. Each one's step is due again on its item,
// unless the item has moved on or has another step due, so the loop starts
// the step again.
func (h *Handlers) RecoverAtStart(ctx context.Context) {
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_items SET step_due = (
			SELECT s.step FROM outpost_item_sessions s WHERE s.item_number = outpost_items.number AND s.state = 'running'
			ORDER BY s.started_at DESC LIMIT 1)
		WHERE step_due = '' AND state NOT IN ('done', 'abandoned')
		AND EXISTS (SELECT 1 FROM outpost_item_sessions s WHERE s.item_number = outpost_items.number AND s.state = 'running')`); err != nil {
		h.log().Warn("items: taking up the sessions of the stopped server", "error", err)
	}
	h.failRunning(ctx, `1 = 1`)
}

// HeldNumbers answers the package numbers the items of the workspace hold
// that are neither done nor abandoned.
func HeldNumbers(ctx context.Context, q Querier, workspaceID string) ([]int, error) {
	rows, err := q.QueryContext(ctx, `SELECT package_number FROM outpost_items
		WHERE workspace_id = ? AND package_number <> '' AND state NOT IN ('done', 'abandoned')`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if v, err := strconv.Atoi(s); err == nil {
			out = append(out, v)
		}
	}
	return out, rows.Err()
}
