package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/intercept"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/secrets"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/vault"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// Where a task's volume is mounted, and where its repository is cloned
// before it is moved into place.
const (
	VolumeMount = "/outpost"
	cloneDir    = VolumeMount + "/repo.tmp"
)

// RootPreparation gives the volume to the user every exec after it runs
// as, unless it is theirs already. It runs as root on every start.
const RootPreparation = `[ "$(stat -c %u:%g /outpost)" = 1000:1000 ] || chown 1000:1000 /outpost`

// rootUser is the user of the root preparation.
const rootUser = "0:0"

// failureLines is how many of a failed step's last lines of output its
// failure holds.
const failureLines = 20

// stopTimeout bounds the engine calls made after a start was abandoned,
// such as removing its container.
const stopTimeout = 30 * time.Second

// ContainerName is the name of task n's container and of its volume.
func ContainerName(n int64) string { return fmt.Sprintf("outpost-task-%d", n) }

// errStopping is the error of a write the runner refused because it is
// shutting down.
var errStopping = errors.New("the task runner is shutting down")

// Runner runs the tasks' sessions. It admits tasks to the awake limit,
// starts each one's session in a goroutine of its own, follows its agent's
// events into the transcript, and moves the task's state.
//
// Each task has a lock (lock) under which a turn starts. A stop the runner
// causes itself is marked expected (stopAgent), so the end of an agent it
// stopped is not handled as the agent's own. Once Shutdown has begun, the
// runner writes no state, transcript event or notice.
type Runner struct {
	db      *sql.DB
	vault   *vault.Vault
	eng     engine.Engine
	openHub func(hub.Spec) (hub.Hub, error)
	opts    Options
	log     *slog.Logger

	// base is the context of every start; Shutdown cancels it.
	base   context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// admitMu decides admission to the awake limit.
	admitMu sync.Mutex

	// writeMu is held shared by every write of the runner and exclusively
	// by Shutdown, which sets stopping under it.
	writeMu  sync.RWMutex
	stopping bool

	// sessionURL is the URL sessions reach the server at; nil gives them
	// no MCP server.
	sessionURL func() string
	egressPort func() string

	mu     sync.Mutex
	closed bool
	// refreshNoticed is when each task was last told that a Codex login
	// could not be refreshed.
	refreshNoticed map[int64]time.Time
	locks          map[int64]*sync.Mutex
	sessions       map[int64]*session
	procs          map[*trackedProc]struct{}
	// holds counts the holds open on each task (Hold), scripts the
	// workspace scripts running for it.
	holds   map[int64]int
	scripts map[int64]int
	// services are the services started in each task's container.
	services map[int64]*serviceSet
	// turns are the messages whose turn each task's agent is taking.
	turns map[int64]Message
	// onSessionStart is the hook of a claude-code session's start, onEnd
	// that of a task's or a session's end.
	onSessionStart func(ctx context.Context, s SessionStart) (agent.Guard, error)
	onEnd          func(ctx context.Context, n int64, reason string)
	shutdown       sync.Once
}

// session is what the runner holds of a task's session: the start running
// for it, the agent run it started, and the secrets its latest start gave,
// with which the agent is started again.
type session struct {
	cancel context.CancelFunc
	// done is closed when the start launched last has ended.
	done  chan struct{}
	run   *agentRun
	given map[string]string
	// guard is what the session start hook answered for the session.
	guard agent.Guard
	// interrupted is set by Recover for a task whose turn a stopped server
	// interrupted; the next start ends that turn with MsgRestarted.
	interrupted bool
	// begun is set once this runner started the session, or relaunched
	// its agent after a restart: the session's notes were delivered.
	begun bool
}

// agentRun is an agent run the runner follows.
type agentRun struct {
	run agent.Run
	// expected is set before the runner stops the run itself.
	expected atomic.Bool
	// account is the account the run's turns run on, which a turn on
	// another account changes (agentFor); guarded by the task's lock.
	account storedAccount
}

// NewRunner returns the runner of the tasks stored in db, running their
// containers on eng.
func NewRunner(db *sql.DB, v *vault.Vault, eng engine.Engine, openHub func(hub.Spec) (hub.Hub, error), opts Options) *Runner {
	if eng == nil {
		eng = engine.Unavailable
	}
	if openHub == nil {
		openHub = hub.Open
	}
	opts = opts.WithDefaults()
	// The loops' contexts carry the server's clock.
	ctx, cancel := context.WithCancel(clock.With(context.Background(), opts.Now))
	return &Runner{
		db: db, vault: v, eng: eng, openHub: openHub, opts: opts, log: slog.Default(),
		base: ctx, cancel: cancel,
		locks: map[int64]*sync.Mutex{}, sessions: map[int64]*session{}, procs: map[*trackedProc]struct{}{},
		holds: map[int64]int{}, scripts: map[int64]int{}, services: map[int64]*serviceSet{}, turns: map[int64]Message{},
	}
}

// Options are the runner's settings, defaults filled.
func (r *Runner) Options() Options { return r.opts }

// SetSessionURL gives the runner the URL sessions reach the server at,
// asked at each agent launch: the agent's MCP server is <url>/api/v1/mcp.
// It is set before Recover.
func (r *Runner) SetSessionURL(url func() string) { r.sessionURL = url }

// SetEgressPort gives the runner the port of the egress proxy, asked at
// each start: the sessions' proxy URL is on the session URL's host. It is
// set before Recover.
func (r *Runner) SetEgressPort(port func() string) { r.egressPort = port }

// revoke revokes every token of task n's session, which has ended.
func (r *Runner) revoke(ctx context.Context, n int64) {
	if err := sessions.RevokeSession(context.WithoutCancel(ctx), r.db, n, time.Now()); err != nil {
		r.log.Warn("revoking the session's tokens", "task", n, "error", err)
	}
}

// lock takes task n's lock and returns its release.
func (r *Runner) lock(n int64) func() {
	r.mu.Lock()
	l, ok := r.locks[n]
	if !ok {
		l = &sync.Mutex{}
		r.locks[n] = l
	}
	r.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// write runs fn unless the runner is shutting down, when it answers
// errStopping.
func (r *Runner) write(fn func() error) error {
	r.writeMu.RLock()
	defer r.writeMu.RUnlock()
	if r.stopping {
		return errStopping
	}
	return fn()
}

// exec runs a statement through write.
func (r *Runner) exec(ctx context.Context, query string, args ...any) error {
	return r.write(func() error {
		_, err := r.db.ExecContext(context.WithoutCancel(ctx), query, args...)
		return err
	})
}

// appendEvent appends an event to the task's transcript through write; a
// failure is logged, since the session goes on without it.
func (r *Runner) appendEvent(ctx context.Context, t *task, kind, author string, data map[string]any) {
	err := r.write(func() error {
		_, err := AppendEvent(context.WithoutCancel(ctx), r.db, t.id, kind, author, data)
		return err
	})
	if err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("appending to the transcript", "task", t.number, "kind", kind, "error", err)
	}
}

// notice appends a notice holding text.
func (r *Runner) notice(ctx context.Context, t *task, text string) {
	r.appendEvent(ctx, t, agent.KindNotice, "", map[string]any{"text": text})
}

// Start starts task n's session again: it sets the task starting and
// launches its start in a goroutine of its own, which removes any
// container of the task first. On a volume that ran .agents/setup only
// .agents/resume runs, and once the prompt was sent the agent waits for
// the next message.
func (r *Runner) Start(ctx context.Context, n int64) error {
	changed, err := r.moveState(ctx, n, StateStarting, "")
	if err != nil {
		return err
	}
	if !changed {
		return errNoTask
	}
	r.launch(n)
	return nil
}

// launch runs the start of task n in a goroutine of its own, with a
// context that ends at Shutdown or when the task's start is cancelled.
// A start already running for the task is cancelled.
func (r *Runner) launch(n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	s := r.session(n)
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithCancel(r.base)
	done := make(chan struct{})
	s.cancel, s.done = cancel, done
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		defer cancel()
		r.start(ctx, n)
	}()
}

// goTask runs fn in a goroutine the runner waits for at Shutdown, with a
// context Shutdown ends.
func (r *Runner) goTask(fn func(ctx context.Context)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errStopping
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn(r.base)
	}()
	return nil
}

// isClosed reports whether Shutdown has begun.
func (r *Runner) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// Credential answers the value task n's session holds for the variable
// name, as the egress proxy puts it in place of its placeholder: from the
// moment the session's start begins, resume included, until it ends; and
// nothing, for any name, while the task is failed or archived.
func (r *Runner) Credential(ctx context.Context, n int64, name string) (string, bool) {
	var state, owner string
	var archivedAt sql.NullString
	if err := r.db.QueryRowContext(ctx, `SELECT state, archived_at, owner_id FROM outpost_tasks WHERE number = ?`, n).
		Scan(&state, &archivedAt, &owner); err != nil || archivedAt.Valid || state == StateFailed || state == StateArchived {
		return "", false
	}
	if v, ok := strings.CutPrefix(name, ReviewerPrefix); ok {
		return r.reviewerCredential(ctx, owner, v)
	}
	r.mu.Lock()
	s, ok := r.sessions[n]
	var account storedAccount
	var v string
	if ok {
		if s.run != nil {
			account = s.run.account
		}
		v, ok = s.given[name]
	}
	r.mu.Unlock()
	if name == accounts.CodexAccessToken && isCodexLogin(account) && r.opts.CodexLogins != nil {
		tokens, err := r.opts.CodexLogins.Current(ctx, account.ID)
		var refresh *accounts.RefreshError
		switch {
		case errors.As(err, &refresh):
			r.refreshNotice(ctx, n, account.ID, refresh)
		case err != nil:
			r.log.Warn("reading a codex login", "task", n, "error", err)
			return "", false
		}
		return tokens.AccessToken, true
	}
	if account.ID != "" && slices.Contains(agent.CredentialVars(account.Agent, account.Kind), name) {
		// The agent's credential, of the account its current turn runs on.
		opened, err := r.vault.Open(account.sealed)
		if err != nil {
			r.log.Warn("opening an agent's credential", "task", n, "error", err)
			return "", false
		}
		return string(opened), true
	}
	return v, ok
}

// ReviewerPrefix begins the names of the reviewer's credential variables,
// which the egress proxy answers with the owner's own claude-code
// credential.
const ReviewerPrefix = "REVIEWER_"

// ReviewerKind is the kind of the owner's claude-code account the
// reviewer runs on: their latest; sql.ErrNoRows when they have none.
func ReviewerKind(ctx context.Context, db *sql.DB, owner string) (string, error) {
	kind, _, err := reviewerAccount(ctx, db, owner)
	return kind, err
}

func reviewerAccount(ctx context.Context, db *sql.DB, owner string) (string, []byte, error) {
	var kind string
	var sealed []byte
	err := db.QueryRowContext(ctx, `SELECT kind, sealed FROM outpost_agent_accounts
		WHERE owner_id = ? AND agent = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, owner, accounts.AgentClaudeCode).Scan(&kind, &sealed)
	return kind, sealed, err
}

// reviewerCredential answers the reviewer's variable with the owner's
// claude-code credential, when the variable is the one of its kind.
func (r *Runner) reviewerCredential(ctx context.Context, owner, variable string) (string, bool) {
	kind, sealed, err := reviewerAccount(ctx, r.db, owner)
	if err != nil || !slices.Contains(agent.CredentialVars(accounts.AgentClaudeCode, kind), variable) {
		return "", false
	}
	opened, err := r.vault.Open(sealed)
	if err != nil {
		r.log.Warn("opening the reviewer's credential", "error", err)
		return "", false
	}
	return string(opened), true
}

// OutpostEnv is the egress proxy's and its CA's variables of task n's
// execs.
func (r *Runner) OutpostEnv(ctx context.Context, n int64) (map[string]string, error) {
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return nil, err
	}
	return r.withOutpostEnv(ctx, t, nil)
}

// sessionCredential is what the driver gets for the account's credential:
// a Codex subscription's container auth.json, else the placeholder of its
// first variable. The credential itself stays on the server, which the
// egress proxy answers the placeholders with.
func (r *Runner) sessionCredential(ctx context.Context, t *task, account storedAccount) (string, error) {
	if t.agent == accounts.AgentCodex && isCodexLogin(account) {
		opened, err := r.vault.Open(account.sealed)
		if err != nil {
			return "", fmt.Errorf("opening the credential of task %d: %w", t.number, err)
		}
		return r.codexCredential(ctx, t, account, opened)
	}
	if vars := agent.CredentialVars(t.agent, account.Kind); len(vars) > 0 {
		return intercept.Placeholder(vars[0]), nil
	}
	return "", nil
}

// isCodexLogin reports whether the account is a Codex ChatGPT login.
func isCodexLogin(a storedAccount) bool {
	return a.Agent == accounts.AgentCodex && a.Kind == accounts.KindSubscription
}

// codexCredential answers the session's credential of a Codex ChatGPT
// login: the container's auth.json, made after any refresh. A login that
// cannot be read fails the start; a refresh that fails goes on with the
// stored tokens and tells the member.
func (r *Runner) codexCredential(ctx context.Context, t *task, account storedAccount, stored []byte) (string, error) {
	var tokens accounts.Tokens
	var err error
	if r.opts.CodexLogins == nil {
		tokens, err = accounts.ParseAuthJSON(stored)
	} else {
		tokens, err = r.opts.CodexLogins.Current(ctx, account.ID)
	}
	var refresh *accounts.RefreshError
	switch {
	case errors.As(err, &refresh):
		r.refreshNotice(ctx, t.number, account.ID, refresh)
	case err != nil && strings.HasPrefix(err.Error(), "codex login: "):
		return "", failed("%s", err.Error())
	case err != nil:
		return "", err
	}
	return string(accounts.ContainerAuthJSON(tokens, r.now())), nil
}

// refreshNotice tells task n's member that the Codex login of the account
// could not be refreshed, at most once an hour.
func (r *Runner) refreshNotice(ctx context.Context, n int64, accountID string, refresh *accounts.RefreshError) {
	now := r.now()
	r.mu.Lock()
	last, told := r.refreshNoticed[n]
	if told && now.Sub(last) < time.Hour {
		r.mu.Unlock()
		return
	}
	if r.refreshNoticed == nil {
		r.refreshNoticed = map[int64]time.Time{}
	}
	r.refreshNoticed[n] = now
	r.mu.Unlock()
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		r.log.Warn("telling a codex login's refresh failed", "task", n, "error", err)
		return
	}
	r.notice(ctx, t, "the ChatGPT login of account "+accountID+" could not be refreshed: "+refresh.Reason+"; reconnect the account")
}

// session returns task n's session, made when it has none; r.mu is held.
func (r *Runner) session(n int64) *session {
	s, ok := r.sessions[n]
	if !ok {
		s = &session{}
		r.sessions[n] = s
	}
	return s
}

// stopAgent marks the agent run of task n expected to end and closes it.
func (r *Runner) stopAgent(n int64) {
	r.mu.Lock()
	var ar *agentRun
	if s, ok := r.sessions[n]; ok {
		ar, s.run = s.run, nil
	}
	r.mu.Unlock()
	if ar != nil {
		ar.expected.Store(true)
		ar.run.Close()
	}
}

// startFailure is a start that failed with the message the task shows.
type startFailure struct{ msg string }

func (e *startFailure) Error() string { return e.msg }

func failed(format string, args ...any) error {
	return &startFailure{msg: fmt.Sprintf(format, args...)}
}

// withOutput is a failure's message with the last lines of the output.
func withOutput(msg, output string) string {
	if last := strings.TrimRight(engine.LastLines(output, failureLines), "\n"); last != "" {
		return msg + "\n" + last
	}
	return msg
}

// start runs task n's start. A failure appends a notice of its message
// and then sets the task failed with it, unless the start was abandoned:
// the runner shutting down, or the task's start cancelled (by an archive,
// or by a start launched after it). The place the failed task held under
// the awake limit goes to the oldest queued task.
func (r *Runner) start(ctx context.Context, n int64) {
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		r.log.Warn("starting a task", "task", n, "error", err)
		return
	}
	if t.archivedAt.Valid {
		// Archived after its start was launched and before the archive
		// could cancel it.
		return
	}
	err = r.startSession(ctx, t)
	if err == nil || ctx.Err() != nil || errors.Is(err, errStopping) {
		return
	}
	msg := err.Error()
	var sf *startFailure
	if !errors.As(err, &sf) {
		r.log.Warn("starting a task", "task", n, "error", err)
	}
	r.ended(ctx, n, EndTask)
	r.stopAgent(n)
	r.mu.Lock()
	if s, ok := r.sessions[n]; ok {
		s.given = nil
	}
	r.mu.Unlock()
	r.notice(ctx, t, msg)
	// The session's tokens go before the task shows failed, so that no
	// reader sees a failed task whose token still works.
	r.revoke(ctx, n)
	if _, err := r.moveState(ctx, n, StateFailed, msg); err != nil {
		r.log.Warn("recording a failed start", "task", n, "error", err)
		return
	}
	r.admitWaiting(ctx)
}

// startSession prepares the task's container and volume, runs the
// scripts and starts the agent; see the steps below. Any failure after its
// container started removes the container and keeps the volume.
func (r *Runner) startSession(ctx context.Context, t *task) (err error) {
	r.stopAgent(t.number)
	if t.restartDue {
		if err := r.takeOwnersAccount(ctx, t); err != nil {
			return err
		}
	}
	r.mu.Lock()
	s := r.session(t.number)
	interrupted := s.interrupted
	s.interrupted, s.begun = false, true
	r.mu.Unlock()
	eng := r.engine()
	name := ContainerName(t.number)
	ws, err := workspaces.ForSession(ctx, r.db, r.vault, t.workspaceID)
	if err != nil {
		return err
	}

	// Any container of the task goes first: one task, one container.
	if t.containerID != "" {
		if err := eng.Remove(ctx, t.containerID); err != nil {
			return failed("%s", err.Error())
		}
	}
	if _, err := eng.EnsureVolume(ctx, name); err != nil {
		return failed("%s", err.Error())
	}
	id, err := eng.Start(ctx, engine.ContainerSpec{
		Name: name, Image: ws.Image, Volumes: map[string]string{name: VolumeMount},
		CPUs: r.opts.CPUs, MemoryMB: r.opts.MemoryMB, Network: r.opts.TaskNetwork,
	})
	if err != nil {
		return failed("%s", err.Error())
	}
	defer func() {
		// A start the runner's shutdown ended leaves the container; any
		// other failure removes it.
		if err != nil && !r.isClosed() {
			// The failed session's diff is kept, when its repository
			// has one.
			if t.promptSent {
				r.snapshotDiff(context.WithoutCancel(ctx), t)
			}
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
			defer cancel()
			if rerr := eng.Remove(rctx, id); rerr != nil {
				r.log.Warn("removing the container of a failed start", "task", t.number, "error", rerr)
			}
		}
	}()
	if err := r.exec(ctx, `UPDATE outpost_tasks SET container_id = ? WHERE id = ?`, id, t.id); err != nil {
		return err
	}
	t.containerID = id

	if err := r.prepare(ctx, t, ws, id); err != nil {
		return err
	}
	if err := r.commitAs(ctx, t, id); err != nil {
		return err
	}
	given, err := r.enterSession(ctx, t, ws, id)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.resumeWork(ctx, t, id, given); err != nil {
		return err
	}
	if err := r.startGuard(ctx, t, id); err != nil {
		return err
	}
	// The session's notes are its first turn, ahead of the prompt and of
	// every queued message.
	unlock := r.lock(t.number)
	_, err = r.sessionNotes(ctx, t)
	unlock()
	if err != nil {
		return err
	}
	if t.promptSent {
		// The conversation goes on with the oldest queued message, or the
		// next one sent; a turn a stopped server interrupted ends first.
		unlock := r.lock(t.number)
		defer unlock()
		if interrupted {
			r.notice(ctx, t, MsgRestarted)
		}
		return r.advance(ctx, t.number, StateStarting)
	}
	if interrupted {
		unlock := r.lock(t.number)
		r.notice(ctx, t, MsgRestarted)
		unlock()
	}
	return r.startAgent(ctx, t, id, given)
}

// enterSession gives the session in container id its own token (an
// earlier session's go first), brings a resumed task's repository to what
// was pushed to its branch, and answers the secrets the session is given.
func (r *Runner) enterSession(ctx context.Context, t *task, ws workspaces.Session, id string) (map[string]string, error) {
	r.revoke(ctx, t.number)
	token, err := sessions.Issue(context.WithoutCancel(ctx), r.db, t.ownerID, t.number, time.Now())
	if err != nil {
		return nil, err
	}
	if err := sessions.Install(ctx, r.engine(), id, token); err != nil {
		return nil, failed("%s", err.Error())
	}
	if err := r.resumeBranch(ctx, t, ws, id); err != nil {
		return nil, err
	}
	if err := r.installCA(ctx, t, id); err != nil {
		return nil, err
	}
	given, err := r.secretsFor(ctx, t)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.session(t.number).given = given
	r.mu.Unlock()
	return r.withOutpostEnv(ctx, t, withPlaceholders(given))
}

// resumeWork runs the workspace's scripts and services in the started
// container and, for a woken task, appends what woke it, before the agent
// gets anything.
func (r *Runner) resumeWork(ctx context.Context, t *task, id string, given map[string]string) error {
	if err := r.runScripts(ctx, t, id, given); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.startServices(ctx, t, id, given); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.wokenBy != "" {
		// What woke the task is told once it runs again, before what
		// woke it is delivered.
		r.notice(ctx, t, "woken by "+t.wokenBy)
		if err := r.exec(ctx, `UPDATE outpost_tasks SET woken_by = '' WHERE id = ?`, t.id); err != nil {
			return err
		}
	}
	return nil
}

// prepare gives the volume to the agent's user, makes HOME, and, when the
// volume holds no repository yet, clones the base branch (on Parley from
// the task's fork) and checks out the task's branch.
func (r *Runner) prepare(ctx context.Context, t *task, ws workspaces.Session, id string) error {
	steps := []struct {
		what string
		spec engine.ExecSpec
	}{
		{"preparing the volume", engine.ExecSpec{Cmd: []string{"sh", "-c", RootPreparation},
			Env: map[string]string{"PATH": agent.Path}, User: rootUser}},
		{"making HOME", engine.ExecSpec{Cmd: []string{"mkdir", "-p", agent.Home},
			Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User}},
	}
	for _, s := range steps {
		code, out, err := r.runExec(ctx, id, s.spec, 0)
		if err != nil {
			return err
		}
		if code != 0 {
			return failed("%s", withOutput(fmt.Sprintf("%s: exit code %d", s.what, code), out))
		}
	}
	code, _, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"test", "-d", agent.Workdir}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}, 0)
	if err != nil || code == 0 {
		return err
	}
	return r.clone(ctx, t, ws, id)
}

// clone clones the task's base branch into the volume with the hub's
// credential and nothing else, and checks out the task's branch.
func (r *Runner) clone(ctx context.Context, t *task, ws workspaces.Session, id string) error {
	hb, err := r.openHub(ws.Spec)
	if err != nil {
		return err
	}
	url := t.forkURL
	switch {
	case ws.Hub == hub.KindParley && url == "":
		if url, err = hb.CreateFork(ctx, fmt.Sprintf("t%d", t.number)); err != nil {
			return failed("fork: %s", err.Error())
		}
		if err := r.exec(ctx, `UPDATE outpost_tasks SET fork_url = ? WHERE id = ?`, url, t.id); err != nil {
			return err
		}
		t.forkURL = url
	case ws.Hub != hub.KindParley:
		if url = hb.CloneURL(); url == "" {
			if err := hb.Reachable(ctx); err != nil {
				return failed("clone: %s", err.Error())
			}
			url = hb.CloneURL()
		}
	}
	steps := []struct {
		what string
		spec engine.ExecSpec
	}{
		{"clone", engine.ExecSpec{
			Cmd: []string{"sh", "-c", `rm -rf "$2" && git clone --quiet --branch "$0" -- "$1" "$2"`, t.baseBranch, url, cloneDir},
			Env: baseEnv(hb.CloneEnv()), Workdir: VolumeMount, User: agent.User,
		}},
		checkoutStep(ctx, r, t, url, hb),
		{"move", engine.ExecSpec{
			Cmd: []string{"mv", cloneDir, agent.Workdir},
			Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
		}},
	}
	for _, s := range steps {
		code, out, err := r.runExec(ctx, id, s.spec, 0)
		if err != nil {
			return err
		}
		if code != 0 {
			return failed("%s", withOutput(fmt.Sprintf("%s: exit code %d", s.what, code), out))
		}
	}
	return nil
}

// cloneStep is one step of a clone.
type cloneStep = struct {
	what string
	spec engine.ExecSpec
}

// childScript starts a spawned child's branch $2 at its starting commit
// $3, fetched with the parent's branch $1 from the parent's remote $0, and
// pushes it.
const childScript = `git fetch --quiet -- "$0" "+refs/heads/$1:refs/outpost/parent" && git checkout --quiet -b "$2" "$3" && git push --quiet origin "$2"`

// checkoutStep is the clone's checkout of the task's branch: a new
// branch where the base branch stands, or, for a spawned child, at its
// starting commit, pushed.
func checkoutStep(ctx context.Context, r *Runner, t *task, url string, hb hub.Hub) cloneStep {
	if t.baseSHA == "" || t.parentKind != KindParentTask {
		return cloneStep{"checkout", engine.ExecSpec{
			Cmd: []string{"git", "checkout", "--quiet", "-b", t.branch},
			Env: baseEnv(nil), Workdir: cloneDir, User: agent.User,
		}}
	}
	remote := url
	var fork string
	if err := r.db.QueryRowContext(ctx, `SELECT fork_url FROM outpost_tasks WHERE number = ?`, t.parent).Scan(&fork); err == nil && fork != "" {
		remote = fork
	}
	return cloneStep{"checkout of the starting commit", engine.ExecSpec{
		Cmd: []string{"sh", "-c", childScript, remote, Branch(t.parent), t.branch, t.baseSHA},
		Env: baseEnv(hb.CloneEnv()), Workdir: cloneDir, User: agent.User,
	}}
}

// KindParentTask is the parent_kind of a task's child.
const KindParentTask = "task"

// ErrNoStartingCommit is PushedHead's error for a branch with no pushed
// commit of its own.
var ErrNoStartingCommit = errors.New("push a starting commit first")

// headScript answers the head of branch $1 pushed to the remote $0, after
// fetching it and the base branch $3 of origin $2, or nothing when the
// branch was not pushed or the base branch holds its head.
const headScript = `out=$(git ls-remote -- "$0" "refs/heads/$1") || exit
head=$(printf '%s\n' "$out" | cut -f1)
[ -n "$head" ] || exit 0
git fetch --quiet -- "$0" "+refs/heads/$1:refs/outpost/spawn-head" || exit
git fetch --quiet -- "$2" "+refs/heads/$3:refs/outpost/spawn-base" || exit
git merge-base --is-ancestor "$head" refs/outpost/spawn-base && exit 0
echo "$head"`

// PushedHead answers the head of task n's branch as pushed to its remote,
// read in its running container through the runner ctx carries:
// ErrNoStartingCommit when nothing was pushed or origin's base branch,
// fetched first, already holds it.
func PushedHead(ctx context.Context, n int64) (string, error) {
	r := runnerOf(ctx)
	if r == nil {
		return "", errNoRunner
	}
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return "", err
	}
	if t.containerID == "" {
		return "", ErrNoStartingCommit
	}
	ws, err := workspaces.ForSession(ctx, r.db, r.vault, t.workspaceID)
	if err != nil {
		return "", err
	}
	hb, err := r.openHub(ws.Spec)
	if err != nil {
		return "", err
	}
	remote, err := remoteOf(ctx, t, ws, hb)
	if err != nil {
		return "", err
	}
	origin := hb.CloneURL()
	if origin == "" {
		if err := hb.Reachable(ctx); err != nil {
			return "", err
		}
		origin = hb.CloneURL()
	}
	code, out, err := r.runExec(ctx, t.containerID, engine.ExecSpec{
		Cmd: []string{"sh", "-c", headScript, remote, t.branch, origin, t.baseBranch},
		Env: baseEnv(hb.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}, gitTimeout)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("%s", withOutput(fmt.Sprintf("reading the pushed head: exit code %d", code), out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	head := strings.TrimSpace(lines[len(lines)-1])
	if len(head) < 40 {
		return "", ErrNoStartingCommit
	}
	return head, nil
}

// reservedName reports whether a secret is named like a variable Outpost
// sets in a session: HOME, PATH, OUTPOST_*, or an agent's credential
// variable.
func reservedName(name string) bool {
	switch name {
	case "HOME", "PATH", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY":
		return true
	}
	if _, ok := outpostVars[name]; ok {
		return true
	}
	return strings.HasPrefix(name, "OUTPOST_")
}

// sessionEnv answers the environment of task t's session: the secrets of
// its latest start, or, when this runner did not start it (a server
// restarted since), the secrets read again and kept for the session; and
// the proxy and CA variables.
func (r *Runner) sessionEnv(ctx context.Context, t *task) (map[string]string, error) {
	r.mu.Lock()
	var given map[string]string
	if s, ok := r.sessions[t.number]; ok {
		given = s.given
	}
	r.mu.Unlock()
	if given == nil {
		var err error
		if given, err = r.secretsFor(ctx, t); err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.session(t.number).given = given
		r.mu.Unlock()
	}
	return r.withOutpostEnv(ctx, t, withPlaceholders(given))
}

// secretsFor reads the secrets the session receives, leaves out each one
// named like a variable Outpost sets with a notice, and records the use of
// every secret given and of a team key in the audit log, the task's owner
// the actor.
func (r *Runner) secretsFor(ctx context.Context, t *task) (map[string]string, error) {
	sources, err := secrets.ForSessionSources(ctx, r.db, r.vault, t.ownerID, t.workspaceID)
	if err != nil {
		return nil, err
	}
	account, err := accountOf(ctx, r.db, t.accountID)
	if err != nil {
		return nil, err
	}
	given := map[string]string{}
	var entries []audit.Entry
	actor := audit.Actor{Kind: audit.ActorMember, ID: t.ownerID}
	details := map[string]any{"task": t.number}
	for _, s := range sources {
		if reservedName(s.Name) {
			r.notice(ctx, t, "secret "+s.Name+" is named like a variable Outpost sets; not given")
			continue
		}
		given[s.Name] = s.Value
		e := audit.Entry{Actor: actor, Action: audit.ActionSecretUse, SubjectKind: audit.SubjectTeamSecret, SubjectID: s.Name, Details: details}
		if s.Scope == secrets.ScopeMember {
			e.SubjectKind, e.SubjectID = audit.SubjectMemberSecret, t.ownerID+":"+s.Name
		}
		entries = append(entries, e)
	}
	if account.Team {
		entries = append(entries, audit.Entry{Actor: actor, Action: audit.ActionTeamAccountUse,
			SubjectKind: audit.SubjectTeamKey, SubjectID: account.ID, Details: details})
	}
	err = r.write(func() error {
		tx, err := r.db.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, e := range entries {
			if err := audit.Record(context.WithoutCancel(ctx), tx, e); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	return given, err
}

// providerSecrets are the secrets given to resume and the agent as their
// placeholders, which the egress proxy answers with their values at the
// hosts they are bound to.
var providerSecrets = []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENROUTER_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN"}

// withPlaceholders is the secrets given with each provider secret's value
// replaced by its placeholder.
func withPlaceholders(given map[string]string) map[string]string {
	env := maps.Clone(given)
	for _, name := range providerSecrets {
		if _, ok := env[name]; ok {
			env[name] = intercept.Placeholder(name)
		}
	}
	return env
}

// storedAccount is an account or team key with its sealed credential.
type storedAccount struct {
	ID     string
	Agent  string
	Kind   string
	Team   bool
	sealed []byte
}

// accountOf reads the account id.
func accountOf(ctx context.Context, db *sql.DB, id string) (storedAccount, error) {
	var a storedAccount
	var owner string
	err := db.QueryRowContext(ctx, `SELECT id, owner_id, agent, kind, sealed FROM outpost_agent_accounts WHERE id = ?`, id).
		Scan(&a.ID, &owner, &a.Agent, &a.Kind, &a.sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return a, failed("the task's account was removed; connect an account and retry")
	}
	a.Team = owner == ""
	return a, err
}

// startAgent starts the agent with the task's credential and the secrets,
// and sends the prompt as its first turn, under the task's lock.
func (r *Runner) startAgent(ctx context.Context, t *task, id string, given map[string]string) error {
	unlock := r.lock(t.number)
	defer unlock()
	// An archive cancels the start under the task's lock.
	if err := ctx.Err(); err != nil {
		return err
	}
	account, err := accountOf(ctx, r.db, t.accountID)
	if err != nil {
		return err
	}
	ar, err := r.runAgent(ctx, t, id, given, false, account)
	if err != nil {
		return err
	}
	r.turnEvent(ctx, t, "", account)
	r.appendEvent(ctx, t, agent.KindUser, t.ownerID, map[string]any{"text": t.prompt, "mode": ModeQueue})
	if _, err := r.moveState(ctx, t.number, StateWorking, ""); err != nil {
		return err
	}
	if err := r.startTurn(ctx, t.number); err != nil {
		return err
	}
	if err := ar.run.Turn(t.prompt); err != nil {
		return failed("agent: %s", err.Error())
	}
	return r.exec(ctx, `UPDATE outpost_tasks SET prompt_sent = 1 WHERE id = ?`, t.id)
}

// runAgent starts the agent in the container id with the account's
// credential and the secrets given, resuming the task's agent session when
// resume is set and it has one, and follows its run; task n's lock is
// held. The agent's session id is stored as soon as the driver knows it,
// before the agent writes any event.
func (r *Runner) runAgent(ctx context.Context, t *task, id string, given map[string]string, resume bool, account storedAccount) (*agentRun, error) {
	credential, err := r.sessionCredential(ctx, t, account)
	if err != nil {
		return nil, err
	}
	driver, err := agent.For(t.agent)
	if err != nil {
		return nil, err
	}
	column, sessionID := sessionColumn(t)
	if !resume {
		sessionID = ""
	}
	var mcp agent.MCP
	if r.sessionURL != nil {
		if url := r.sessionURL(); url != "" {
			mcp = agent.MCP{URL: strings.TrimSuffix(url, "/") + "/api/v1/mcp", HeadersHelper: sessions.HeadersHelper}
		}
	}
	run, err := driver.Start(ctx, r.engine(), id, agent.Session{
		Agent: t.agent, Model: t.model, SessionID: sessionID, MCP: mcp,
		Credential: credential, CredentialKind: account.Kind, Env: given, Guard: r.guardOf(t.number),
		Logger: r.log.With("task", t.number),
		OnSession: func(sid string) {
			err := r.exec(context.Background(), `UPDATE outpost_tasks SET `+column+` = ? WHERE id = ?`, sid, t.id)
			if err != nil && !errors.Is(err, errStopping) {
				r.log.Warn("storing the agent's session id", "task", t.number, "error", err)
			}
		},
	})
	if err != nil {
		return nil, failed("agent: %s", err.Error())
	}
	ar := &agentRun{run: run, account: account}
	r.mu.Lock()
	closed := r.closed
	if !closed {
		r.session(t.number).run = ar
		r.wg.Add(1)
	}
	r.mu.Unlock()
	if closed {
		ar.expected.Store(true)
		run.Close()
		return nil, errStopping
	}
	go func() {
		defer r.wg.Done()
		r.follow(t, ar)
	}()
	return ar, nil
}

// sessionColumn is the column of the task's agent session id, and the id
// stored in it.
func sessionColumn(t *task) (column, id string) {
	if t.agent == accounts.AgentCodex {
		return "agent_session_id", t.agentSessionID
	}
	return "session_id", t.sessionID
}

// follow stores the run's events in the task's transcript until the run
// ends, and sets the task idle at each turn's result. The agent's output
// after a result that finds the task idle is a turn the agent started by
// itself (a message steered as its last turn ended), and the task works
// again until that turn's result. A run that ends without the runner
// stopping it leaves a working task idle; the driver has written the
// notice of an agent that exited without a result.
func (r *Runner) follow(t *task, ar *agentRun) {
	ctx := context.Background()
	afterResult := false
	last := ""
	for ev := range ar.run.Events() {
		if ar.expected.Load() {
			continue
		}
		if afterResult && (ev.Kind == agent.KindAgent || ev.Kind == agent.KindTool) {
			afterResult = false
			r.agentTurnStarted(ctx, t)
		}
		r.appendEvent(ctx, t, ev.Kind, "", eventData(ev))
		if text, ok := ev.Data["text"].(string); ok && ev.Kind == agent.KindAgent {
			last = text
		}
		if ev.Kind == agent.KindResult {
			r.recordUsage(ctx, t.number, ev)
			r.resultOf(ctx, t, r.setTurn(t.number, Message{}), ev)
			r.turnEnded(ctx, t)
			r.resulted(ctx, t.number, last)
			last = ""
			afterResult = true
		}
	}
	if err := ar.run.Wait(); err != nil && !ar.expected.Load() {
		r.log.Warn("the agent's run ended", "task", t.number, "error", err)
	}
	r.mu.Lock()
	if s, ok := r.sessions[t.number]; ok && s.run == ar {
		s.run = nil
	}
	r.mu.Unlock()
	if !ar.expected.Load() {
		// The run ended on its own: the actions its session held end too.
		r.ended(ctx, t.number, EndSession)
		r.turnEnded(ctx, t)
	}
}

// recordUsage records the usage of the result ev of task n's turn,
// {input_tokens, output_tokens}, none counting as 0, against the account
// the turn ran on (the account its last turn event names) and that
// account's owner, none for a team key.
func (r *Runner) recordUsage(ctx context.Context, n int64, ev agent.Event) {
	u, _ := ev.Data["usage"].(map[string]any)
	count := func(k string) int64 {
		switch v := u[k].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		case float64:
			return int64(v)
		}
		return 0
	}
	err := r.write(func() error {
		_, err := r.db.ExecContext(ctx, `INSERT INTO outpost_turn_usage (task_number, turn, user_id, account_id,
			input_tokens, output_tokens, created_at)
			SELECT x.number, x.turn, NULLIF(a.owner_id, ''), COALESCE(a.id, ''), ?, ?, ? FROM outpost_tasks x
			LEFT JOIN outpost_agent_accounts a ON a.id = (SELECT json_extract(e.data, '$.account.id') FROM outpost_transcript e
				WHERE e.task_id = x.id AND e.kind = ? ORDER BY e.seq DESC LIMIT 1)
			WHERE x.number = ?`, count("input_tokens"), count("output_tokens"), r.stamp(), KindTurn, n)
		return err
	})
	if err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("recording a turn's usage", "task", n, "error", err)
	}
}

// setTurn records m as the message whose turn task n's agent takes, the
// zero Message for none, and answers the one it replaced.
func (r *Runner) setTurn(n int64, m Message) Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.turns[n]
	if m.ID == "" {
		delete(r.turns, n)
	} else {
		r.turns[n] = m
	}
	return prev
}

// resultOf acts on the result ev of the turn of message m: a check-in's
// turn that ended in an error notifies the task's owner.
func (r *Runner) resultOf(ctx context.Context, t *task, m Message, ev agent.Event) {
	if failed, _ := ev.Data["is_error"].(bool); !failed || m.Source != SourceCheckin {
		return
	}
	ctx = clock.With(ctx, r.opts.Now)
	err := r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			return notify.Notify(ctx, tx, notify.Event{
				Type: notify.TypeCheckinFailed, Title: fmt.Sprintf("Check-in failed on task %d", t.number),
				Body: strings.TrimPrefix(m.Text, checkinPrefix), Link: fmt.Sprintf("/tasks/%d", t.number),
			}, []string{t.ownerID})
		})
	})
	if err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("notifying a failed check-in", "task", t.number, "error", err)
	}
}

// agentTurnStarted moves an idle task to working, under its lock, for a
// turn the agent started by itself; a task in any other state stays.
func (r *Runner) agentTurnStarted(ctx context.Context, t *task) {
	unlock := r.lock(t.number)
	defer unlock()
	moved, err := r.moveState(ctx, t.number, StateWorking, "", StateIdle)
	if err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("starting the agent's own turn", "task", t.number, "error", err)
	}
	if moved {
		// The turn is the agent's own, not a message's, on its run's
		// account.
		r.setTurn(t.number, Message{})
		if err := r.startTurn(ctx, t.number); err != nil && !errors.Is(err, errStopping) {
			r.log.Warn("recording the agent's own turn", "task", t.number, "error", err)
		}
		if ar := r.currentRun(t.number); ar != nil {
			r.turnEvent(ctx, t, "", ar.account)
		}
	}
}

// startTurn records that a turn of task n starts, with the task's mode,
// which judges the turn's guarded actions whatever the mode becomes.
func (r *Runner) startTurn(ctx context.Context, n int64) error {
	return r.exec(ctx, `UPDATE outpost_tasks SET turn = turn + 1, turn_mode = mode WHERE number = ?`, n)
}

// turnEnded moves a working task on at the end of its turn, under its
// lock: to the oldest queued message's turn, or idle.
func (r *Runner) turnEnded(ctx context.Context, t *task) {
	unlock := r.lock(t.number)
	defer unlock()
	if err := r.advance(ctx, t.number, StateWorking); err != nil && !errors.Is(err, errStopping) {
		r.log.Warn("ending a turn", "task", t.number, "error", err)
	}
}

// advance moves task n on from the state from, which it must still be in
// (working at a turn's end, starting at the end of a start that sent no
// prompt, idle when a message came), with the task's lock held: the
// oldest message queued for it is delivered as the next turn, else the
// task is idle. A message is delivered by appending its user event, then
// giving it to the agent's run, which is started again, resuming the
// agent's session, when none runs. An agent that does not start, or does
// not take the message, leaves the message queued, with a notice, and
// the task is started again, in a new container, as when its container
// is gone; at the end of such a start, the task is left idle instead.
func (r *Runner) advance(ctx context.Context, n int64, from string) error {
	ctx = context.WithoutCancel(ctx)
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return err
	}
	if t.state != from || t.archivedAt.Valid {
		return nil
	}
	// The agent of an idle task is relaunched after a restart at its next
	// message: a session start, whose notes go first.
	if r.currentRun(n) == nil && r.relaunching(n) {
		if _, err := r.queueNotes(ctx, t); err != nil {
			return err
		}
	}
	idle := func() error {
		_, err := r.moveState(ctx, n, StateIdle, "", from)
		return err
	}
	m, err := oldestQueued(ctx, r.db, t.id)
	if errors.Is(err, sql.ErrNoRows) {
		return idle()
	}
	if err != nil {
		return err
	}
	if t.restartDue {
		if err := r.restartForOwner(ctx, t); err != nil {
			return err
		}
	}
	account, by, err := r.turnAccount(ctx, t, m)
	if err != nil {
		return err
	}
	ar, err := r.agentFor(ctx, t, account)
	if err != nil {
		if errors.Is(err, errStopping) {
			return err
		}
		msg := err.Error()
		if sf := (*startFailure)(nil); !errors.As(err, &sf) {
			msg = "agent: " + msg
		}
		r.notice(ctx, t, msg)
		return r.startAgain(ctx, t, from, idle)
	}
	err = r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_messages SET state = ?, delivered_at = ? WHERE id = ?`,
				MessageDelivered, now(), m.ID); err != nil {
				return err
			}
			if err := publishMessage(ctx, tx, t.number, t.ownerID, m.ID, MessageDelivered); err != nil {
				return err
			}
			_, err := setState(ctx, tx, t.number, StateWorking, "")
			return err
		})
	})
	if err != nil {
		return err
	}
	r.turnEvent(ctx, t, by, account)
	r.appendEvent(ctx, t, agent.KindUser, m.Author, map[string]any{"text": m.Text, "mode": m.Mode})
	// Recorded before the agent has it: the turn's result may come at once.
	r.setTurn(t.number, m)
	if err := r.startTurn(ctx, t.number); err != nil {
		return err
	}
	if err := give(ar.run, m.Text); err != nil {
		r.setTurn(t.number, Message{})
		r.notice(ctx, t, "the agent did not take the message, which is queued again: "+err.Error())
		r.stopAgent(t.number)
		err := r.write(func() error {
			return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
				res, err := tx.ExecContext(ctx, `UPDATE outpost_messages SET state = ?, delivered_at = NULL WHERE id = ? AND state = ?`,
					MessageQueued, m.ID, MessageDelivered)
				if err != nil {
					return err
				}
				if changed, _ := res.RowsAffected(); changed == 0 {
					return nil
				}
				return publishMessage(ctx, tx, t.number, t.ownerID, m.ID, MessageQueued)
			})
		})
		if err != nil {
			return err
		}
		return r.startAgain(ctx, t, from, idle)
	}
	return nil
}

// startAgain starts task t again when its agent could not be reached from
// the state from, which leaves the queued messages for the start to
// deliver; at the end of a start (from starting), idle leaves it idle.
func (r *Runner) startAgain(ctx context.Context, t *task, from string, idle func() error) error {
	if from == StateStarting {
		return idle()
	}
	return r.Start(ctx, t.number)
}

// give starts a turn with the message text, or, when a turn runs that
// the runner did not start (the agent started one with a message steered
// as its last turn ended), writes it into that turn.
func give(run agent.Run, text string) error {
	err := run.Turn(text)
	if errors.Is(err, agent.ErrBusy) {
		err = run.Send(text)
	}
	return err
}

// currentRun is the agent run of task n, nil when none runs.
func (r *Runner) currentRun(n int64) *agentRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[n]; ok {
		return s.run
	}
	return nil
}

// agentFor answers the agent run of the task on the account, starting the
// agent in the task's container, resuming its session, when none runs;
// task n's lock is held. A run on another account takes the account's
// credential for its next exec (codex), or is ended and started again,
// resuming its session (claude-code). The agent gets the secrets of the
// task's latest start, or, when this runner did not start it, the secrets
// read again.
func (r *Runner) agentFor(ctx context.Context, t *task, account storedAccount) (*agentRun, error) {
	if ar := r.currentRun(t.number); ar != nil {
		if ar.account.ID == account.ID {
			return ar, nil
		}
		if t.agent == accounts.AgentCodex {
			credential, err := r.sessionCredential(ctx, t, account)
			if err != nil {
				return nil, err
			}
			if err := ar.run.SetCredential(account.Kind, credential); err != nil {
				return nil, err
			}
			r.mu.Lock()
			ar.account = account
			r.mu.Unlock()
			return ar, nil
		}
		r.stopAgent(t.number)
	}
	if t.containerID == "" {
		return nil, errors.New("the task has no container")
	}
	given, err := r.sessionEnv(ctx, t)
	if err != nil {
		return nil, err
	}
	sctx, cancel := context.WithTimeout(r.base, stopTimeout)
	defer cancel()
	return r.runAgent(sctx, t, t.containerID, given, true, account)
}

// HandOver makes the member to the owner of task n in tx, as an accepted
// offer or a reassign does. Its agent is restarted before the next turn
// on to's account, resolved then (none leaves the turn to ask for one),
// with to's personal secrets and committing as to; its services start
// again with those secrets. A turn that runs finishes as it began.
func HandOver(ctx context.Context, tx *sql.Tx, n int64, to string) error {
	_, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET owner_id = ?, restart_due = 1 WHERE number = ?`, to, n)
	return err
}

// takeOwnersAccount gives task t the account of its owner for its agent,
// "" when they have none, once it changed hands.
func (r *Runner) takeOwnersAccount(ctx context.Context, t *task) error {
	id := ""
	a, err := accounts.Resolve(ctx, r.db, t.ownerID, t.agent)
	switch {
	case err == nil:
		id = a.ID
	case !errors.Is(err, accounts.ErrNoAccount):
		return err
	}
	if err := r.exec(ctx, `UPDATE outpost_tasks SET account_id = ?, restart_due = 0 WHERE id = ?`, id, t.id); err != nil {
		return err
	}
	t.accountID, t.restartDue = id, false
	return nil
}

// restartForOwner ends the agent and the services of task t, which
// changed hands, so that its next turn starts the agent again, resuming
// its session, on the new owner's account, secrets and session token,
// and starts its services with those secrets, the repository committing
// as the owner; task t's lock is held.
func (r *Runner) restartForOwner(ctx context.Context, t *task) error {
	r.stopAgent(t.number)
	r.mu.Lock()
	if s, ok := r.sessions[t.number]; ok {
		s.given = nil
	}
	r.mu.Unlock()
	if err := r.takeOwnersAccount(ctx, t); err != nil {
		return err
	}
	if t.containerID == "" {
		return nil
	}
	// The agent's token is the new owner's: the previous owner's may be
	// revoked with them.
	r.revoke(ctx, t.number)
	token, err := sessions.Issue(context.WithoutCancel(ctx), r.db, t.ownerID, t.number, time.Now())
	if err != nil {
		return err
	}
	if err := sessions.Install(ctx, r.engine(), t.containerID, token); err != nil {
		return failed("%s", err.Error())
	}
	if err := r.commitAs(ctx, t, t.containerID); err != nil {
		return err
	}
	env, err := r.sessionEnv(ctx, t)
	if err != nil {
		return err
	}
	r.stopServices(t.number)
	return r.startServices(ctx, t, t.containerID, env)
}

// commitAs sets the repository of task t in the container id to commit
// as its owner: git config user.name and user.email.
func (r *Runner) commitAs(ctx context.Context, t *task, id string) error {
	var username, email string
	if err := r.db.QueryRowContext(ctx, `SELECT username, email FROM users WHERE id = ?`, t.ownerID).Scan(&username, &email); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"user.name", username}, {"user.email", email}} {
		code, out, err := r.runExec(ctx, id, engine.ExecSpec{
			Cmd: []string{"git", "config", kv[0], kv[1]}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
		}, gitTimeout)
		if err != nil {
			return err
		}
		if code != 0 {
			return failed("git config %s: %s", kv[0], strings.TrimSpace(out))
		}
	}
	return nil
}

// MsgRestarted is the notice that ends a turn a stopped server
// interrupted.
const MsgRestarted = "the server restarted during this turn"

// Recover takes up, when the server starts, the tasks a stopped server
// left on their way: each task found working has its turn ended and is
// started again, each one found starting is started again, and the tasks
// found queued are admitted while places are free under the awake limit.
//
// A working task's start, like every start, replaces its container, which
// ends the interrupted agent; it runs .agents/resume and leaves the task
// idle with the notice MsgRestarted as the last event of the turn, so that
// the next message resumes the agent's session. Its prompt counts as sent
// once the agent's session id is stored, since the agent took the prompt
// in that session; with none stored, the start sends the prompt again, to
// a new session, after the notice.
func (r *Runner) Recover(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	rows, err := r.db.QueryContext(ctx,
		`SELECT number, state FROM outpost_tasks WHERE state IN (?, ?, ?) AND archived_at IS NULL ORDER BY number`,
		StateWorking, StateStarting, StateQueued)
	if err != nil {
		return err
	}
	var restart []int64
	var interrupted []int64
	queued := false
	for rows.Next() {
		var n int64
		var state string
		if err := rows.Scan(&n, &state); err != nil {
			rows.Close()
			return err
		}
		switch state {
		case StateWorking:
			interrupted = append(interrupted, n)
			restart = append(restart, n)
		case StateStarting:
			restart = append(restart, n)
		default:
			queued = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, n := range interrupted {
		if err := r.exec(ctx, `UPDATE outpost_tasks SET prompt_sent = CASE WHEN agent = ? THEN agent_session_id != '' ELSE session_id != '' END WHERE number = ?`,
			accounts.AgentCodex, n); err != nil {
			errs = append(errs, fmt.Errorf("task %d: %w", n, err))
			continue
		}
		r.mu.Lock()
		r.session(n).interrupted = true
		r.mu.Unlock()
	}
	// The tasks started again count toward the awake limit before any
	// queued task is admitted.
	for _, n := range restart {
		if err := r.Start(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("task %d: %w", n, err))
		}
	}
	if queued {
		r.admitMu.Lock()
		err := r.admitQueued(ctx)
		r.admitMu.Unlock()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Shutdown stops the runner: from its first moment the runner writes no
// state, transcript event or notice; it then ends every start, closes
// every agent run, marked expected, kills every exec it started, and waits
// for its goroutines until ctx ends. The containers stay.
func (r *Runner) Shutdown(ctx context.Context) error {
	r.shutdown.Do(func() {
		r.writeMu.Lock()
		r.stopping = true
		r.writeMu.Unlock()

		r.mu.Lock()
		r.closed = true
		var runs []*agentRun
		for _, s := range r.sessions {
			if s.run != nil {
				runs = append(runs, s.run)
				s.run = nil
			}
		}
		procs := make([]*trackedProc, 0, len(r.procs))
		for p := range r.procs {
			procs = append(procs, p)
		}
		r.mu.Unlock()

		r.cancel()
		for _, ar := range runs {
			ar.expected.Store(true)
			ar.run.Close()
		}
		for _, p := range procs {
			_ = p.Kill()
		}
	})
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// engine is the engine every call of the runner goes through: it keeps
// each exec until it has ended, so that Shutdown can kill it.
func (r *Runner) engine() engine.Engine { return trackingEngine{Engine: r.eng, r: r} }

type trackingEngine struct {
	engine.Engine
	r *Runner
}

func (e trackingEngine) Exec(ctx context.Context, id string, spec engine.ExecSpec) (engine.Proc, error) {
	p, err := e.Engine.Exec(ctx, id, spec)
	if err != nil {
		return nil, err
	}
	tp := &trackedProc{Proc: p, r: e.r}
	e.r.mu.Lock()
	closed := e.r.closed
	if !closed {
		e.r.procs[tp] = struct{}{}
	}
	e.r.mu.Unlock()
	if closed {
		_ = p.Kill()
	}
	return tp, nil
}

// trackedProc is an exec the runner keeps until it has ended.
type trackedProc struct {
	engine.Proc
	r *Runner
}

func (p *trackedProc) Wait() (int, error) {
	code, err := p.Proc.Wait()
	p.r.mu.Lock()
	delete(p.r.procs, p)
	p.r.mu.Unlock()
	return code, err
}

// setState sets task n's state to `to` in tx, and its failure to failure
// ("" clears it), when the task is not archived and, with from given, is in
// one of those states; it records the event task.state {from, to} when the
// state changes. It reports whether the task was set.
func setState(ctx context.Context, tx *sql.Tx, n int64, to, failure string, from ...string) (bool, error) {
	var state, owner string
	var archived sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT state, owner_id, archived_at FROM outpost_tasks WHERE number = ?`, n).
		Scan(&state, &owner, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if archived.Valid || (len(from) > 0 && !slices.Contains(from, state)) {
		return false, nil
	}
	var f any
	if failure != "" {
		f = failure
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET state = ?, failure = ? WHERE number = ?`, to, f, n); err != nil {
		return false, err
	}
	if state != to {
		if _, err := events.Publish(ctx, tx, events.Task(events.TaskState, n, owner,
			map[string]string{"from": state, "to": to})); err != nil {
			return false, err
		}
	}
	return true, nil
}

// moveState runs setState in a transaction of its own, through the
// runner's write.
// A task that becomes idle has its last turn end at Options.Now: the
// result of a turn, or the end of a start, which the idle timeout counts
// from.
func (r *Runner) moveState(ctx context.Context, n int64, to, failure string, from ...string) (bool, error) {
	var changed bool
	err := r.write(func() error {
		return events.WithTx(context.WithoutCancel(ctx), r.db, func(tx *sql.Tx) error {
			var err error
			changed, err = setState(context.WithoutCancel(ctx), tx, n, to, failure, from...)
			if err != nil || !changed || to != StateIdle {
				return err
			}
			_, err = tx.ExecContext(context.WithoutCancel(ctx),
				`UPDATE outpost_tasks SET last_turn_end_at = ? WHERE number = ?`, r.stamp(), n)
			return err
		})
	})
	return changed, err
}

// publishMessage records the event task.message {id, state} of a message
// of task n in tx.
func publishMessage(ctx context.Context, tx *sql.Tx, n int64, owner, id, state string) error {
	_, err := events.Publish(ctx, tx, events.Task(events.TaskMessage, n, owner, map[string]string{"id": id, "state": state}))
	return err
}
