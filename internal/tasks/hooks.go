package tasks

import (
	"context"
	"database/sql"
	"sync"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/engine"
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
	onText    []TextFunc
	onResult  []func(ctx context.Context, n int64, text string)
}

// OnResult registers fn to run after each turn of a task ends with a
// result: text is the turn's last agent message. ctx carries the runner.
func OnResult(fn func(ctx context.Context, n int64, text string)) {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	hooks.onResult = append(hooks.onResult, fn)
}

// resulted runs the result hooks of task n's turn.
func (r *Runner) resulted(ctx context.Context, n int64, text string) {
	hooks.mu.Lock()
	fns := append([]func(context.Context, int64, string){}, hooks.onResult...)
	hooks.mu.Unlock()
	ctx = WithRunner(clock.With(ctx, r.opts.Now), r)
	for _, fn := range fns {
		fn(ctx, n, text)
	}
}

// The kinds of text a person writes to a task, as OnText's hooks get them.
const (
	TextMessage = "message"
	TextNote    = "note"
	TextComment = "comment"
)

// TextFunc is a hook on the text a person writes to task n: kind is
// TextMessage, TextNote or TextComment.
type TextFunc func(ctx context.Context, tx *sql.Tx, n int64, authorID, kind, text string) error

// OnText registers fn to run once for each message, note and comment a
// person writes to a task (not a comment's message, nor Outpost's own), in
// the transaction that stores it: an error rolls the text back.
func OnText(fn TextFunc) {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	hooks.onText = append(hooks.onText, fn)
}

// textWritten runs the text hooks for the author's text to task n in tx.
func textWritten(ctx context.Context, tx *sql.Tx, n int64, authorID, kind, text string) error {
	hooks.mu.Lock()
	fns := append([]TextFunc(nil), hooks.onText...)
	hooks.mu.Unlock()
	for _, fn := range fns {
		if err := fn(ctx, tx, n, authorID, kind, text); err != nil {
			return err
		}
	}
	return nil
}

// DB is the database of the runner ctx carries, nil without one: what a
// hook given no database reads.
func DB(ctx context.Context) *sql.DB {
	if r := runnerOf(ctx); r != nil {
		return r.db
	}
	return nil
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

// SessionStart is what a session start hook is given: the task, its
// agent, the container its session runs in and the URL it reaches the
// server at.
type SessionStart struct {
	Number      int64
	Agent       string
	ContainerID string
	Engine      engine.Engine
	SessionURL  string
}

// OnSessionStart registers fn to run when a claude-code session of the
// runner's tasks starts, after .agents/setup and .agents/resume and
// before the agent: what it answers goes to the agent, and an error fails
// the start with "guard: <error>". It is the runner's, not the package's,
// so that each server's runner keeps its own.
func (r *Runner) OnSessionStart(fn func(ctx context.Context, s SessionStart) (agent.Guard, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onSessionStart = fn
}

// startGuard runs the session start hook for task t's session in the
// container id, and keeps what it answers for the agent's runs.
func (r *Runner) startGuard(ctx context.Context, t *task, id string) error {
	r.mu.Lock()
	fn := r.onSessionStart
	r.mu.Unlock()
	var g agent.Guard
	if fn != nil && t.agent == accounts.AgentClaudeCode {
		url := ""
		if r.sessionURL != nil {
			url = r.sessionURL()
		}
		var err error
		g, err = fn(ctx, SessionStart{Number: t.number, Agent: t.agent, ContainerID: id, Engine: r.engine(), SessionURL: url})
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return failed("guard: %s", err.Error())
		}
	}
	r.mu.Lock()
	r.session(t.number).guard = g
	r.mu.Unlock()
	return nil
}

// guardOf is what the session start hook answered for task n's session.
func (r *Runner) guardOf(n int64) agent.Guard {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session(n).guard
}

// The reasons a task's session ends, as OnEnd's hook is given them.
const (
	EndTask    = "the task ended"
	EndSession = "the session ended"
)

// OnEnd registers fn to run when one of the runner's tasks ends, archived
// or failed (EndTask, even when its agent process ended first), and when
// its session ends otherwise, the task asleep (EndSession); it runs before
// the session's token is revoked. Like OnSessionStart it is the runner's.
func (r *Runner) OnEnd(fn func(ctx context.Context, n int64, reason string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onEnd = fn
}

// ended runs the end hook for task n.
func (r *Runner) ended(ctx context.Context, n int64, reason string) {
	r.mu.Lock()
	fn := r.onEnd
	r.mu.Unlock()
	if fn != nil {
		fn(context.WithoutCancel(ctx), n, reason)
	}
}
