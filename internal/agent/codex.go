package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/engine"
)

// Codex is the driver of the Codex CLI: one exec per turn of `codex exec
// --json`, resumed with `codex exec resume <session>` after the first. It
// cannot be steered.
var Codex Driver = codexDriver{}

type codexDriver struct{}

// execTimeout bounds starting an exec of a turn, which has no context of
// its own.
const execTimeout = 30 * time.Second

// lingerTimeout is how long a turn waits for the last turn's exec to end
// once its result was read, before it kills it.
var lingerTimeout = 30 * time.Second

// writeAuth writes the subscription's auth.json, mode 0600, from standard
// input, so that the credential is in no command line or environment.
const writeAuth = `umask 077 && mkdir -p "$HOME/.codex" && cat > "$HOME/.codex/auth.json" && chmod 600 "$HOME/.codex/auth.json"`

// writeConfig writes $HOME/.codex/config.toml from standard input.
const writeConfig = `mkdir -p "$HOME/.codex" && cat > "$HOME/.codex/config.toml"`

// TokenEnv is the variable a Codex turn reads the session token from.
const TokenEnv = "OUTPOST_TOKEN"

// codexMCPConfig is the config.toml naming Outpost's MCP server, whose
// bearer token Codex reads from TokenEnv.
func codexMCPConfig(m MCP) string {
	return fmt.Sprintf("[mcp_servers.outpost]\nurl = %q\nbearer_token_env_var = %q\n", m.URL, TokenEnv)
}

// withToken runs the codex command line with TokenEnv set to the token
// file's content at the turn's start, so a renewed token is used.
func withToken(cmd []string) []string {
	return append([]string{"sh", "-c", `export ` + TokenEnv + `="$(cat "$HOME/.outpost/token")"; exec codex "$@"`, "codex"}, cmd[1:]...)
}

// Start prepares the session: an API key is given each turn as the
// placeholders of OPENAI_API_KEY and CODEX_API_KEY, which codex exec
// reads; a subscription's container auth.json (s.Credential) is written to $HOME/.codex/auth.json now, and Outpost's MCP server, when
// the session has one, to $HOME/.codex/config.toml. No process runs until
// Turn.
func (codexDriver) Start(ctx context.Context, eng engine.Engine, containerID string, s Session) (Run, error) {
	var cred map[string]string
	switch s.CredentialKind {
	case accounts.KindAPIKey:
		cred = placeholders(CredentialVars(accounts.AgentCodex, accounts.KindAPIKey), "")
	case accounts.KindSubscription:
		if err := runToEnd(ctx, eng, containerID, engine.ExecSpec{
			Cmd: []string{"sh", "-c", writeAuth}, Env: env(Session{}, nil), User: User, MergeStderr: true,
		}, s.Credential); err != nil {
			return nil, fmt.Errorf("writing the codex credential: %w", err)
		}
	case "":
	default:
		return nil, fmt.Errorf("unknown credential kind %q", s.CredentialKind)
	}
	if s.MCP.URL != "" {
		if err := runToEnd(ctx, eng, containerID, engine.ExecSpec{
			Cmd: []string{"sh", "-c", writeConfig}, Env: env(Session{}, nil), User: User, MergeStderr: true,
		}, codexMCPConfig(s.MCP)); err != nil {
			return nil, fmt.Errorf("writing the codex configuration: %w", err)
		}
	}
	return &codexRun{
		emitter: newEmitter(), eng: eng, container: containerID, session: s, env: env(s, cred),
		sessionID: s.SessionID, done: make(chan struct{}),
	}, nil
}

// runToEnd runs an exec with stdin as its input and fails unless it exits
// 0.
func runToEnd(ctx context.Context, eng engine.Engine, containerID string, spec engine.ExecSpec, stdin string) error {
	proc, err := eng.Exec(ctx, containerID, spec)
	if err != nil {
		return err
	}
	go func() {
		_, _ = io.WriteString(proc.Stdin(), stdin)
		_ = proc.Stdin().Close()
	}()
	out, _ := io.ReadAll(proc.Stdout())
	code, err := proc.Wait()
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit code %d: %s", code, strings.TrimSpace(string(out)))
	}
	return nil
}

type codexRun struct {
	*emitter
	eng       engine.Engine
	container string
	session   Session
	env       map[string]string
	done      chan struct{} // closed when the run was closed and its last turn ended

	mu        sync.Mutex
	sessionID string
	turn      bool          // a turn is running: its result is not read yet
	proc      engine.Proc   // the exec of the last turn
	turnDone  chan struct{} // closed when the last turn's exec has ended
}

// Turn runs `codex exec` for the message, once the last turn's exec has
// ended.
func (r *codexRun) Turn(text string) error {
	r.mu.Lock()
	switch {
	case r.isClosing():
		r.mu.Unlock()
		return ErrClosed
	case r.turn:
		r.mu.Unlock()
		return ErrBusy
	}
	r.turn = true
	last := r.turnDone
	turnDone := make(chan struct{})
	r.turnDone = turnDone
	sessionID, execEnv := r.sessionID, r.env
	r.mu.Unlock()

	fail := func(err error) error {
		r.mu.Lock()
		r.turn = false
		r.mu.Unlock()
		close(turnDone)
		return err
	}
	if last != nil && !r.awaitLast(last) {
		return fail(errors.New("the last turn's codex did not end"))
	}
	flags := []string{"--json", "--dangerously-bypass-approvals-and-sandbox", "--model", r.session.Model, "--", text}
	cmd := append([]string{"codex", "exec"}, flags...)
	if sessionID != "" {
		cmd = append([]string{"codex", "exec", "resume", sessionID}, flags...)
	}
	if r.session.MCP.URL != "" {
		cmd = withToken(cmd)
	}
	ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
	defer cancel()
	start := time.Now()
	proc, err := r.eng.Exec(ctx, r.container, engine.ExecSpec{Cmd: cmd, Env: execEnv, Workdir: Workdir, User: User})
	if err != nil {
		return fail(fmt.Errorf("starting codex: %w", err))
	}
	// codex exec reads piped input until it ends before the turn starts.
	_ = proc.Stdin().Close()
	r.mu.Lock()
	r.proc = proc
	closing := r.isClosing()
	r.mu.Unlock()
	if closing {
		_ = proc.Kill()
	}
	go r.read(proc, start, turnDone)
	return nil
}

// awaitLast waits for the last turn's exec, done when last is closed; one
// still running after lingerTimeout is killed. It reports whether the
// exec ended.
func (r *codexRun) awaitLast(last chan struct{}) bool {
	select {
	case <-last:
		return true
	case <-time.After(lingerTimeout):
	}
	r.mu.Lock()
	proc := r.proc
	r.mu.Unlock()
	if proc != nil {
		if err := proc.Kill(); err != nil {
			logger(r.session).Warn("killing the last turn's codex", "error", err)
		}
	}
	select {
	case <-last:
		return true
	case <-time.After(execTimeout):
		return false
	}
}

// read maps the turn's lines until its output ends; an exec that ended
// without a result, not by Close, is noted and ends the turn as an error.
func (r *codexRun) read(proc engine.Proc, start time.Time, turnDone chan struct{}) {
	defer close(turnDone)
	var tail stderrTail
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		tail.read(proc.Stderr(), logger(r.session), r.session.Agent)
	}()
	result := false
	eachLine(proc.Stdout(), func(line []byte) {
		for _, ev := range r.mapLine(line, start) {
			if ev.Kind == KindResult {
				result = true
				r.mu.Lock()
				r.turn = false
				r.mu.Unlock()
			}
			r.emit(ev)
		}
	})
	<-stderrDone
	code, err := proc.Wait()
	if result {
		return
	}
	r.mu.Lock()
	r.turn = false
	sessionID := r.sessionID
	r.mu.Unlock()
	if r.isClosing() {
		return
	}
	if err != nil {
		r.emit(notice("waiting for codex: "+err.Error(), sessionID))
	} else {
		r.emit(exitNotice(code, tail.last(), sessionID))
	}
	r.emit(Event{Kind: KindResult, Data: codexResult(true, start), SessionID: sessionID})
}

func codexResult(failed bool, start time.Time) map[string]any {
	subtype := "success"
	if failed {
		subtype = "error"
	}
	return map[string]any{"is_error": failed, "subtype": subtype, "duration_ms": time.Since(start).Milliseconds()}
}

// codexLine is what the mapping reads of a codex exec --json line.
type codexLine struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Message  string          `json:"message"`
	Item     json.RawMessage `json:"item"`
}

// codexItem is a line's item.
type codexItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Text             string `json:"text"`
	Command          string `json:"command"`
	AggregatedOutput string `json:"aggregated_output"`
	Server           string `json:"server"`
	Tool             string `json:"tool"`
	Arguments        any    `json:"arguments"`
	Result           *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent any `json:"structured_content"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Changes []struct {
		Path string `json:"path"`
	} `json:"changes"`
}

// mapLine maps one line: thread.started gives the session id; the
// item.started of a command_execution or mcp_tool_call is a tool call
// (shell with the command, or <server>.<tool> with its arguments) and its
// item.completed the result; the item.completed of an agent_message is an
// agent event and of a file_change a notice of the paths; turn.completed
// and turn.failed are the result. An error line is a notice of its
// message: Codex writes one for every retry of a turn that may still
// succeed, and turn.failed ends a turn that does not. Reasoning, todo_list
// and web_search items, item.updated and turn.started make nothing; a line
// that is not JSON, or of another type, is a notice holding it.
func (r *codexRun) mapLine(raw []byte, start time.Time) []Event {
	var ln codexLine
	if err := json.Unmarshal(raw, &ln); err != nil || ln.Type == "" {
		return []Event{notice(string(raw), r.currentSession())}
	}
	r.mu.Lock()
	changed := ln.Type == "thread.started" && ln.ThreadID != "" && ln.ThreadID != r.sessionID
	if changed {
		r.sessionID = ln.ThreadID
	}
	sessionID := r.sessionID
	r.mu.Unlock()
	if changed {
		r.session.reportSession(sessionID)
	}
	event := func(kind string, data map[string]any) []Event {
		return []Event{{Kind: kind, Data: data, SessionID: sessionID}}
	}
	switch ln.Type {
	case "thread.started", "turn.started", "item.updated":
		return nil
	case "turn.completed":
		return event(KindResult, codexResult(false, start))
	case "turn.failed":
		return event(KindResult, codexResult(true, start))
	case "error":
		return event(KindNotice, map[string]any{"text": ln.Message})
	case "item.started", "item.completed":
		var item codexItem
		if json.Unmarshal(ln.Item, &item) != nil {
			break
		}
		started := ln.Type == "item.started"
		switch item.Type {
		case "command_execution":
			if started {
				return event(KindTool, map[string]any{"name": "shell", "input": item.Command})
			}
			return event(KindTool, map[string]any{"tool_use_id": item.ID, "output": item.AggregatedOutput})
		case "mcp_tool_call":
			if started {
				return event(KindTool, map[string]any{"name": item.Server + "." + item.Tool, "input": item.Arguments})
			}
			return event(KindTool, map[string]any{"tool_use_id": item.ID, "output": mcpOutput(item)})
		case "reasoning", "todo_list", "web_search":
			return nil
		}
		if started {
			return nil
		}
		switch item.Type {
		case "agent_message":
			return event(KindAgent, map[string]any{"text": item.Text})
		case "file_change":
			paths := make([]string, len(item.Changes))
			for i, c := range item.Changes {
				paths[i] = c.Path
			}
			return event(KindNotice, map[string]any{"text": "files changed: " + strings.Join(paths, ", ")})
		}
	}
	return []Event{notice(string(raw), sessionID)}
}

// mcpOutput is an MCP tool call's output: its error's message, else the
// text of its result's content, else its structured content as JSON.
func mcpOutput(item codexItem) string {
	if item.Error != nil && item.Error.Message != "" {
		return item.Error.Message
	}
	if item.Result == nil {
		return ""
	}
	var texts []string
	for _, c := range item.Result.Content {
		if c.Type == "text" {
			texts = append(texts, c.Text)
		}
	}
	if len(texts) == 0 && item.Result.StructuredContent != nil {
		data, _ := json.Marshal(item.Result.StructuredContent)
		return string(data)
	}
	return strings.Join(texts, "\n")
}

func (r *codexRun) currentSession() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionID
}

// Send starts a turn when none is running; Codex cannot take a message
// during one.
func (r *codexRun) Send(text string) error {
	r.mu.Lock()
	busy := r.turn
	r.mu.Unlock()
	if busy {
		return ErrCannotSteer
	}
	return r.Turn(text)
}

// SetCredential gives the next exec the credential: an API key as its
// variables' placeholders, a subscription's container auth.json written to
// $HOME/.codex/auth.json now.
func (r *codexRun) SetCredential(kind, credential string) error {
	var cred map[string]string
	switch kind {
	case accounts.KindAPIKey:
		cred = placeholders(CredentialVars(accounts.AgentCodex, accounts.KindAPIKey), "")
	case accounts.KindSubscription:
		ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
		defer cancel()
		if err := runToEnd(ctx, r.eng, r.container, engine.ExecSpec{
			Cmd: []string{"sh", "-c", writeAuth}, Env: env(Session{}, nil), User: User, MergeStderr: true,
		}, credential); err != nil {
			return fmt.Errorf("writing the codex credential: %w", err)
		}
	default:
		return fmt.Errorf("unknown credential kind %q", kind)
	}
	s := r.session
	s.Credential, s.CredentialKind = credential, kind
	r.mu.Lock()
	r.session, r.env = s, env(s, cred)
	r.mu.Unlock()
	return nil
}

func (r *codexRun) Events() <-chan Event { return r.events }

func (r *codexRun) Wait() error {
	<-r.done
	return nil
}

// Close kills the running turn's exec, and closes the events once it has
// ended.
func (r *codexRun) Close() {
	r.mu.Lock()
	if !r.close() {
		r.mu.Unlock()
		return
	}
	proc, last := r.proc, r.turnDone
	r.mu.Unlock()
	if proc != nil {
		_ = proc.Kill()
	}
	go func() {
		if last != nil {
			<-last
		}
		close(r.events)
		close(r.done)
	}()
}
