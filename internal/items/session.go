package items

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// Where an item session works: the item's volume at VolumeMount, its
// repository at agent.Workdir and the files its prompt names in FilesDir.
const (
	VolumeMount = "/outpost"
	FilesDir    = agent.Home + "/.outpost"
	cloneDir    = VolumeMount + "/repo.tmp"
	rootUser    = "0:0"
)

// Volume is item n's volume, which every session of the item mounts.
func Volume(n int64) string { return fmt.Sprintf("outpost-item-%d", n) }

// errStopping ends a session the server's shutdown stopped.
var errStopping = errors.New("the item loop is shutting down")

// failureLines is how many of the last lines of an exec's output a
// session's failure names.
const failureLines = 20

// session is one session of an item: its step, the container it runs in
// and what its execs are given.
type session struct {
	id        string
	item      Item
	step      Step
	ws        workspaces.Session
	hub       hub.Hub
	container string
	// env is the proxy's and the CA's variables of the agent's execs.
	env map[string]string
	run *running
	// turn is the step's agent turn, which a step's after may run again.
	turn Turn
	// findings is the number of the findings file a revision wrote.
	findings int
}

// refusal is a session the spec check refused: the version found, "" for
// none, and the problem.
type refusal struct{ version, problem string }

func (r *refusal) Error() string { return r.problem }

// Turn is what an agent turn of a step is given: the prompt, the files the
// prompt names, written under FilesDir, and the workspace role whose model
// runs it.
type Turn struct {
	Prompt string
	Files  map[string]string
	Role   string
}

// stepRun is what a step does in its session: the turn it gives the
// agent, and what it does with the agent's last text once the branch is
// pushed; or, for a step that runs no agent, check, which runs once the
// item's branch is checked out. A step whose agent's work Outpost counts
// has ended in place of the push and after: it runs once the agent's turn
// ended, whatever the turn answered, with the turn's error.
type stepRun struct {
	turn  func(ctx context.Context, h *Handlers, s *session) (Turn, error)
	after func(ctx context.Context, h *Handlers, s *session, text string) error
	check func(ctx context.Context, h *Handlers, s *session) error
	ended func(ctx context.Context, h *Handlers, s *session, text string, turnErr error) error
}

// turnFailed is an agent turn whose result was an error, with the
// result's subtype.
type turnFailed struct{ subtype string }

func (e *turnFailed) Error() string { return "the agent's turn failed: " + e.subtype }

// steps are the steps' runs, by step; packages of a later step add
// theirs.
var steps = map[Step]stepRun{}

// StartSession runs item n's session of the step to its end. It is the
// one entry that starts a session, used by the loop and the routes. It
// answers the *StateError of an item whose hold or state does not allow
// the step, and MsgSessionRunning while a session of the item runs, and
// then starts nothing. A session that starts is ended here, whatever
// happens in it: a session the spec check refuses moves a planner's item
// back to new, and leaves another step's item planning with a
// session_failed decision, as any other failure of a session does.
func (h *Handlers) StartSession(ctx context.Context, n int64, step Step) error {
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	if it.Hold != "" {
		return &StateError{Is: it.Hold}
	}
	if !allows(it.State, step) {
		return &StateError{Is: it.State}
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &running{cancel: cancel}
	h.mu.Lock()
	switch {
	case h.closed:
		h.mu.Unlock()
		return errStopping
	case h.sessions[n] != nil:
		h.mu.Unlock()
		return errors.New(MsgSessionRunning)
	}
	if h.sessions == nil {
		h.sessions = map[int64]*running{}
	}
	h.sessions[n] = r
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if h.sessions[n] == r {
			delete(h.sessions, n)
		}
		h.mu.Unlock()
	}()

	s := &session{id: uuid.NewString(), item: it, step: step, run: r}
	if err := h.begin(sctx, s); err != nil {
		return err
	}
	text, err := h.run(sctx, s)
	h.end(context.WithoutCancel(sctx), s, text, err)
	return nil
}

// begin records the session running and takes its step off the item's
// step due, and gives the item its proxy secret.
func (h *Handlers) begin(ctx context.Context, s *session) error {
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_sessions (id, item_number, step, state, started_at)
			VALUES (?, ?, ?, 'running', ?)`, s.id, s.item.Number, string(s.step), format(clock.From(ctx)())); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE outpost_items SET step_due = '', waits_noticed = 0,
			proxy_secret = CASE proxy_secret WHEN '' THEN ? ELSE proxy_secret END WHERE number = ?`,
			hex.EncodeToString(secret), s.item.Number)
		return err
	})
}

// run starts the session's container on the item's volume, checks its
// speca, brings the item's branch into its repository, runs the step's
// agent turn, pushes the branch and runs what the step does after it. It
// answers the agent's last text.
func (h *Handlers) run(ctx context.Context, s *session) (string, error) {
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, s.item.WorkspaceID)
	if err != nil {
		return "", err
	}
	s.ws = ws
	eng := h.engine()
	volume := Volume(s.item.Number)
	if _, err := eng.EnsureVolume(ctx, volume); err != nil {
		return "", err
	}
	id, err := eng.Start(ctx, engine.ContainerSpec{
		Name: volume + "-" + s.id[:8], Image: ws.Image, Volumes: map[string]string{volume: VolumeMount},
		CPUs: h.Options.CPUs, MemoryMB: h.Options.MemoryMB, Network: h.Options.Network,
	})
	if err != nil {
		return "", err
	}
	s.container = id
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_sessions SET container_id = ? WHERE id = ?`, id, s.id); err != nil {
		return "", err
	}
	if err := h.prepare(ctx, s); err != nil {
		return "", err
	}
	version, problem, err := workspaces.SpecaVersion(ctx, eng, id, engine.ExecSpec{
		Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	})
	if err != nil {
		return "", err
	}
	if problem != "" {
		return "", &refusal{version: version, problem: problem}
	}
	if err := workspaces.RecordSpecVersion(ctx, h.DB.SqlDB, s.item.WorkspaceID, version); err != nil {
		return "", err
	}
	if s.hub, err = h.OpenHub(ws.Spec); err != nil {
		return "", err
	}
	if err := h.checkout(ctx, s); err != nil {
		return "", err
	}
	sr, ok := steps[s.step]
	if !ok {
		return "", fmt.Errorf("no session runs the step %s", s.step)
	}
	if sr.check != nil {
		return "", sr.check(ctx, h, s)
	}
	turn, err := sr.turn(ctx, h, s)
	if err != nil {
		return "", err
	}
	s.turn = turn
	text, err := h.agentTurn(ctx, s, turn)
	if sr.ended != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return text, sr.ended(ctx, h, s, text, err)
	}
	if err != nil {
		return "", err
	}
	if err := h.push(ctx, s); err != nil {
		return "", err
	}
	if sr.after != nil {
		if err := sr.after(ctx, h, s, text); err != nil {
			return "", err
		}
	}
	return text, nil
}

// prepare gives the volume to the agent's user, makes HOME and installs
// the egress proxy's CA.
func (h *Handlers) prepare(ctx context.Context, s *session) error {
	if err := h.must(ctx, s, "preparing the volume", engine.ExecSpec{Cmd: []string{"sh", "-c", tasks.RootPreparation},
		Env: baseEnv(nil), User: rootUser}); err != nil {
		return err
	}
	if err := h.must(ctx, s, "making HOME", engine.ExecSpec{Cmd: []string{"mkdir", "-p", agent.Home},
		Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User}); err != nil {
		return err
	}
	if len(h.Options.ProxyCA) == 0 {
		return nil
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: append([]string{"sh", "-c", tasks.CAScript, "sh"}, h.Options.CABundlePaths...), Env: baseEnv(nil),
		Workdir: agent.Home, User: agent.User,
	}, h.Options.ProxyCA)
	if err != nil {
		return err
	}
	if code != 0 {
		return withOutput(fmt.Sprintf("writing the CA files: exit code %d", code), out)
	}
	if strings.TrimSpace(out) == "no bundle" {
		if err := AddNotice(ctx, h.DB.SqlDB, s.item.Number, tasks.MsgNoCABundle); err != nil {
			return err
		}
	}
	return nil
}

// checkout brings the item's branch into the volume's repository: the
// first session clones the default branch, on Parley from the item's
// fork, with the hub's credential and nothing else; every session then
// checks out what was pushed to the item's branch, or, before anything
// was, starts the branch where the repository stands and pushes it.
func (h *Handlers) checkout(ctx context.Context, s *session) error {
	code, _, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"test", "-d", agent.Workdir}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		url, err := h.cloneURL(ctx, s)
		if err != nil {
			return err
		}
		if err := h.must(ctx, s, "clone", engine.ExecSpec{
			Cmd: []string{"sh", "-c", `rm -rf "$2" && git clone --quiet --branch "$0" -- "$1" "$2" && mv "$2" "$3"`,
				s.ws.DefaultBranch, url, cloneDir, agent.Workdir},
			Env: baseEnv(s.hub.CloneEnv()), Workdir: VolumeMount, User: agent.User,
		}); err != nil {
			return err
		}
	}
	// A child a task spawned starts at its starting commit, fetched with
	// the parent's branch from the parent's remote (on Parley its fork).
	var base, parentRemote, parentBranch string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT CASE WHEN i.parent_kind = 'task' THEN i.base_sha ELSE '' END, COALESCE(t.fork_url, ''), COALESCE(t.branch, '')
		FROM outpost_items i LEFT JOIN outpost_tasks t ON i.parent_kind = 'task' AND t.number = i.parent
		WHERE i.number = ?`, s.item.Number).Scan(&base, &parentRemote, &parentBranch); err != nil {
		return err
	}
	if parentRemote == "" {
		parentRemote = "origin"
	}
	return h.must(ctx, s, "checkout", engine.ExecSpec{
		// What an earlier session left in the working copy is dropped
		// first: af-spec refuses a working tree with changes.
		Cmd: []string{"sh", "-c", `git reset --quiet --hard && git clean -fdq || exit
if git ls-remote --exit-code --heads origin "$0" >/dev/null; then
  git fetch --quiet origin "+refs/heads/$0:refs/remotes/origin/$0" && git checkout --quiet -B "$0" "origin/$0"
else
  rc=$?; [ "$rc" -eq 2 ] || exit "$rc"
  if [ -n "$1" ]; then
    git fetch --quiet -- "$2" "+refs/heads/$3:refs/outpost/parent" && git checkout --quiet -B "$0" "$1" || exit
  else
    git checkout --quiet -B "$0" || exit
  fi
  git push --quiet origin "$0"
fi`, s.item.Branch, base, parentRemote, parentBranch},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	})
}

// cloneURL is where the item's repository is cloned from: on Parley the
// item's fork, made on its first session, else the hub's clone URL.
func (h *Handlers) cloneURL(ctx context.Context, s *session) (string, error) {
	if s.ws.Hub == hub.KindParley {
		if s.item.ForkURL != "" {
			return s.item.ForkURL, nil
		}
		url, err := s.hub.CreateFork(ctx, fmt.Sprintf("i%d", s.item.Number))
		if err != nil {
			return "", fmt.Errorf("fork: %w", err)
		}
		if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_items SET fork_url = ? WHERE number = ?`, url, s.item.Number); err != nil {
			return "", err
		}
		s.item.ForkURL = url
		return url, nil
	}
	if url := s.hub.CloneURL(); url != "" {
		return url, nil
	}
	if err := s.hub.Reachable(ctx); err != nil {
		return "", fmt.Errorf("clone: %w", err)
	}
	return s.hub.CloneURL(), nil
}

// push pushes the item's branch with the hub's credential, in an exec of
// Outpost's own after the agent ended, and fetches it back.
func (h *Handlers) push(ctx context.Context, s *session) error {
	return h.must(ctx, s, "push", engine.ExecSpec{
		Cmd: []string{"sh", "-c", `git push --quiet origin "HEAD:refs/heads/$0" && git fetch --quiet origin "+refs/heads/$0:refs/remotes/origin/$0"`,
			s.item.Branch},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	})
}

// agentTurn runs one turn of claude-code on the owner's account with the
// turn's files written, records its events, and answers the agent's last
// text once its result came. The run is closed after its result.
func (h *Handlers) agentTurn(ctx context.Context, s *session, t Turn) (string, error) {
	account, err := accounts.Resolve(ctx, h.DB.SqlDB, s.item.OwnerID, accounts.AgentClaudeCode)
	if errors.Is(err, accounts.ErrNoAccount) {
		return "", errors.New(MsgConnectAccount)
	}
	if err != nil {
		return "", err
	}
	h.mu.Lock()
	s.run.accountID, s.run.accountKind = account.ID, account.Kind
	h.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(t.Files)) {
		if err := h.writeFile(ctx, s, name, t.Files[name]); err != nil {
			return "", err
		}
	}
	model, err := h.modelFor(ctx, s, t.Role)
	if err != nil {
		return "", err
	}
	if s.env, err = h.outpostEnv(ctx, s.item.Number); err != nil {
		return "", err
	}
	run, err := agent.ClaudeCode.Start(ctx, h.engine(), s.container, agent.Session{
		Agent: accounts.AgentClaudeCode, Model: model, CredentialKind: account.Kind, Env: s.env,
		Logger: h.log().With("item", s.item.Number, "step", s.step),
	})
	if err != nil {
		return "", fmt.Errorf("agent: %w", err)
	}
	defer run.Close()
	h.record(ctx, s, agent.KindUser, map[string]any{"text": t.Prompt})
	if err := run.Turn(t.Prompt); err != nil {
		return "", fmt.Errorf("agent: %w", err)
	}
	var text string
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case ev, ok := <-run.Events():
			if !ok {
				if err := run.Wait(); err != nil {
					return "", fmt.Errorf("the agent ended without a result: %w", err)
				}
				return "", errors.New("the agent ended without a result")
			}
			h.record(ctx, s, ev.Kind, ev.Data)
			switch ev.Kind {
			case agent.KindAgent:
				if v, ok := ev.Data["text"].(string); ok {
					text = v
				}
			case agent.KindResult:
				h.addUsage(ctx, s, ev.Data["usage"])
				if isErr, _ := ev.Data["is_error"].(bool); isErr {
					return text, &turnFailed{subtype: fmt.Sprint(ev.Data["subtype"])}
				}
				return text, nil
			}
		}
	}
}

// modelFor is the model of the workspace's role: its model when its
// provider is absent or anthropic; else, or with no model for the role,
// claude-code's default, which an empty model gives, with a notice for
// another provider.
func (h *Handlers) modelFor(ctx context.Context, s *session, role string) (string, error) {
	m, ok := s.ws.Models[role]
	switch {
	case !ok || m.Model == "":
		return "", nil
	case m.Provider == "" || m.Provider == "anthropic":
		return m.Model, nil
	}
	return "", AddNotice(ctx, h.DB.SqlDB, s.item.Number, fmt.Sprintf(
		"%s model %s of provider %s cannot run an item session; using the default", role, m.Model, m.Provider))
}

// writeFile writes a file of the turn under FilesDir.
func (h *Handlers) writeFile(ctx context.Context, s *session, name, content string) error {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `mkdir -p "$1" && cat > "$1/$0"`, name, FilesDir},
		Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}, []byte(content))
	if err != nil {
		return err
	}
	if code != 0 {
		return withOutput(fmt.Sprintf("writing %s: exit code %d", name, code), out)
	}
	return nil
}

// record appends an event of the session to its transcript.
func (h *Handlers) record(ctx context.Context, s *session, kind string, data map[string]any) {
	raw, err := json.Marshal(data)
	if err == nil {
		_, err = h.DB.SqlDB.ExecContext(context.WithoutCancel(ctx), `INSERT INTO outpost_item_transcript (session_id, type, data, created_at)
			VALUES (?, ?, ?, ?)`, s.id, kind, string(raw), format(clock.From(ctx)()))
	}
	if err != nil {
		h.log().Warn("items: recording a session's event", "item", s.item.Number, "error", err)
	}
}

// end ends the session: its container goes, and the item moves as the
// session's outcome says, unless the item was abandoned meanwhile or the
// server is shutting down, which leaves the session running for the next
// start to take up.
func (h *Handlers) end(ctx context.Context, s *session, text string, err error) {
	if s.container != "" {
		rctx, cancel := context.WithTimeout(ctx, stopTimeout)
		if rerr := h.engine().Remove(rctx, s.container); rerr != nil {
			h.log().Warn("items: removing a session's container", "item", s.item.Number, "error", rerr)
		}
		cancel()
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed && err != nil {
		return
	}
	var state, hold string
	if qerr := h.DB.SqlDB.QueryRowContext(ctx, `SELECT state, hold FROM outpost_items WHERE number = ?`, s.item.Number).Scan(&state,
		&hold); qerr != nil {
		h.log().Warn("items: reading an item at its session's end", "item", s.item.Number, "error", qerr)
		return
	}
	if final(state) {
		h.closeSession(ctx, s, "failed", map[string]any{"reason": "the item is " + state})
		return
	}
	// A session a take-over stopped is the person's to finish: no
	// decision asks about it.
	if hold == HoldTakenOver && err != nil {
		h.closeSession(ctx, s, "failed", map[string]any{"reason": "the item was taken over"})
		return
	}
	var ref *refusal
	var limit *limitReached
	switch {
	case errors.As(err, &ref):
		err = h.refuse(ctx, s, ref)
	case errors.As(err, &limit):
		err = h.failAs(ctx, s, "session_limit", limit.reason)
	case err != nil:
		err = h.fail(ctx, s, err.Error())
	default:
		h.closeSession(ctx, s, "ended", map[string]any{"text": text})
	}
	if err != nil {
		h.log().Warn("items: ending a session", "item", s.item.Number, "step", s.step, "error", err)
	}
}

// addUsage adds a result's usage, {input_tokens, output_tokens}, to the
// session's tokens; a result without one adds nothing.
func (h *Handlers) addUsage(ctx context.Context, s *session, usage any) {
	u, ok := usage.(map[string]any)
	if !ok {
		return
	}
	count := func(k string) int64 {
		switch v := u[k].(type) {
		case int64:
			return v
		case float64:
			return int64(v)
		}
		return 0
	}
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_sessions SET input_tokens = input_tokens + ?,
		output_tokens = output_tokens + ? WHERE id = ?`, count("input_tokens"), count("output_tokens"), s.id); err != nil {
		h.log().Warn("items: recording a session's tokens", "item", s.item.Number, "error", err)
	}
}

// closeSession records the session's end and its result.
func (h *Handlers) closeSession(ctx context.Context, s *session, state string, result map[string]any) {
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_sessions SET state = ?, result = ?, ended_at = ?
		WHERE id = ? AND state = 'running'`, state, string(marshal(result)), format(clock.From(ctx)()), s.id); err != nil {
		h.log().Warn("items: recording a session's end", "item", s.item.Number, "error", err)
	}
}

// refuse records the spec check's problem on the item and the workspace.
// A planner session's item goes back to new; another step's fails as any
// failed session does.
func (h *Handlers) refuse(ctx context.Context, s *session, r *refusal) error {
	if err := workspaces.RecordSpecProblem(ctx, h.DB.SqlDB, s.item.WorkspaceID, r.version, r.problem); err != nil {
		return err
	}
	if s.step != StepPlanner {
		return h.fail(ctx, s, r.problem)
	}
	h.closeSession(ctx, s, "failed", map[string]any{"reason": r.problem})
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := Move(ctx, tx, s.item.Number, EventRefused); err != nil {
			return err
		}
		if err := setDue(ctx, tx, s.item.Number, ""); err != nil {
			return err
		}
		return addNotice(ctx, tx, s.item.Number, r.problem)
	})
}

// fail records a failed session: the item keeps its state, with no step
// due and the step that failed, a notice of the reason, and a
// session_failed decision for its owner.
func (h *Handlers) fail(ctx context.Context, s *session, reason string) error {
	return h.failAs(ctx, s, "session_failed", reason)
}

// failAs records a failed session as fail does, with a decision of the
// kind: session_failed, or session_limit for a session that reached the
// agent's turn limit.
func (h *Handlers) failAs(ctx context.Context, s *session, kind, reason string) error {
	title := fmt.Sprintf("The %s session of item %d failed", s.step, s.item.Number)
	if kind == "session_limit" {
		title = fmt.Sprintf("The %s session of item %d reached its turn limit", s.step, s.item.Number)
	}
	h.closeSession(ctx, s, "failed", map[string]any{"reason": reason})
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, s.item.Number); err != nil || !ok {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET step_due = '', failed_step = ?, updated_at = ? WHERE number = ?`,
			string(s.step), format(clock.From(ctx)()), s.item.Number); err != nil {
			return err
		}
		if err := addNotice(ctx, tx, s.item.Number, reason); err != nil {
			return err
		}
		_, err := decisions.Create(ctx, tx, decisions.New{
			Kind: kind, ItemRef: Ref(s.item.Number), Title: title, Body: reason, To: s.item.OwnerID,
		})
		return err
	})
}

// live reads in tx whether item n has not ended: an item abandoned while
// its session ran gets nothing from that session's end.
func live(ctx context.Context, tx *sql.Tx, n int64) (bool, error) {
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM outpost_items WHERE number = ?`, n).Scan(&state); err != nil {
		return false, err
	}
	return !final(state), nil
}

// must runs an exec of the session and fails unless it exits 0.
func (h *Handlers) must(ctx context.Context, s *session, what string, spec engine.ExecSpec) error {
	code, out, err := h.runExec(ctx, s.container, spec, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return withOutput(fmt.Sprintf("%s: exit code %d", what, code), out)
	}
	return nil
}

// runExec runs an exec to its end with stdin as its input, its standard
// error merged into its output, and answers its exit code and the end of
// its output. A session that stops, its context done, kills the exec and
// answers the context's error.
func (h *Handlers) runExec(ctx context.Context, id string, spec engine.ExecSpec, stdin []byte) (int, string, error) {
	spec.MergeStderr = true
	proc, err := h.engine().Exec(ctx, id, spec)
	if err != nil {
		return 0, "", err
	}
	go func() {
		if len(stdin) > 0 {
			_, _ = proc.Stdin().Write(stdin)
		}
		_ = proc.Stdin().Close()
	}()
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		select {
		case <-ctx.Done():
			_ = proc.Kill()
		case <-ended:
		}
	}()
	out, _ := io.ReadAll(proc.Stdout())
	code, err := proc.Wait()
	if ctx.Err() != nil {
		return code, string(out), ctx.Err()
	}
	return code, string(out), err
}

// withOutput is the failure what with the last lines of the output.
func withOutput(what, out string) error {
	out = strings.TrimSuffix(engine.LastLines(out, failureLines), "\n")
	if out == "" {
		return errors.New(what)
	}
	return errors.New(what + "\n" + out)
}

// baseEnv is env with HOME and PATH set over it.
func baseEnv(env map[string]string) map[string]string {
	out := maps.Clone(env)
	if out == nil {
		out = map[string]string{}
	}
	out["HOME"] = agent.Home
	out["PATH"] = agent.Path
	return out
}

// noProxy is what an item session's programs reach without the egress
// proxy.
const noProxy = "localhost,127.0.0.1"

// outpostEnv is the egress proxy's and its CA's variables of item n's
// agent: the proxy's URL with the item's own credentials, i<n> and its
// proxy secret, on the session URL's host and the proxy's port.
func (h *Handlers) outpostEnv(ctx context.Context, n int64) (map[string]string, error) {
	env := map[string]string{}
	if h.Options.EgressPort != nil {
		var secret string
		if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT proxy_secret FROM outpost_items WHERE number = ?`, n).Scan(&secret); err != nil {
			return nil, err
		}
		host := ""
		if h.Options.SessionURL != nil {
			if u, err := url.Parse(h.Options.SessionURL()); err == nil {
				host = u.Hostname()
			}
		}
		proxy := fmt.Sprintf("http://i%d:%s@%s", n, secret, net.JoinHostPort(host, h.Options.EgressPort()))
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = proxy
		}
		env["NO_PROXY"], env["no_proxy"] = noProxy, noProxy
	}
	if len(h.Options.ProxyCA) > 0 {
		env["NODE_EXTRA_CA_CERTS"] = tasks.CAFile
		for _, k := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"} {
			env[k] = tasks.CABundleFile
		}
	}
	return env, nil
}

// Authorize reports whether secret is item n's proxy secret while a
// session of the item runs and the item is neither done nor abandoned:
// the egress proxy's check of an item session's credentials.
func (h *Handlers) Authorize(ctx context.Context, n int64, secret string) bool {
	h.mu.Lock()
	r := h.sessions[n]
	h.mu.Unlock()
	if r == nil {
		return false
	}
	var stored, state string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT proxy_secret, state FROM outpost_items WHERE number = ?`, n).
		Scan(&stored, &state); err != nil {
		return false
	}
	return stored != "" && !final(state) && subtle.ConstantTimeCompare([]byte(stored), []byte(secret)) == 1
}

// Credential answers the value of the variable name of item n's running
// session, as the egress proxy puts it in place of its placeholder: the
// owner's claude-code credential the session's turn runs on, and nothing
// for any other name.
func (h *Handlers) Credential(ctx context.Context, n int64, name string) (string, bool) {
	h.mu.Lock()
	var id, kind string
	if r := h.sessions[n]; r != nil {
		id, kind = r.accountID, r.accountKind
	}
	h.mu.Unlock()
	if id == "" || !slices.Contains(agent.CredentialVars(accounts.AgentClaudeCode, kind), name) {
		return "", false
	}
	var sealed []byte
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT sealed FROM outpost_agent_accounts WHERE id = ?`, id).Scan(&sealed); err != nil {
		return "", false
	}
	opened, err := h.Vault.Open(sealed)
	if err != nil {
		h.log().Warn("items: opening an account's credential", "item", n, "error", err)
		return "", false
	}
	return string(opened), true
}
