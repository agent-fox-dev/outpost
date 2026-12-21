// Package agent runs a coding agent's CLI as an exec in a task's container
// and turns each line it writes into transcript events, by one mapping per
// agent: Claude Code (claude-code) runs as one process per session that
// reads its messages on standard input; Codex (codex) runs one process per
// turn.
package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/intercept"
)

// The kinds of transcript event. A driver makes agent, tool, result and
// notice events; user and script events are the runner's.
const (
	// KindUser is a message of a person: {text, mode}.
	KindUser = "user"
	// KindAgent is the agent's text: {text}.
	KindAgent = "agent"
	// KindTool is a tool call, {name, input}, or its result,
	// {tool_use_id, output}.
	KindTool = "tool"
	// KindResult ends a turn: {is_error, subtype, duration_ms}, with
	// usage {input_tokens, output_tokens} when the agent reported it.
	KindResult = "result"
	// KindScript is a workspace script's outcome: {name, exit_code,
	// output_tail}.
	KindScript = "script"
	// KindNotice is a note of Outpost's or a line no mapping names:
	// {text}.
	KindNotice = "notice"
)

// Where and as whom every agent exec runs: uid 1000 in the repository,
// with its home on the task's volume and a PATH of the usual directories.
const (
	User    = "1000:1000"
	Workdir = "/outpost/repo"
	Home    = "/outpost/home"
	Path    = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// StderrLines is how many of the agent's last lines of standard error the
// notice of an agent that exited without a result holds.
const StderrLines = 20

// ErrCannotSteer is Send's answer during a turn of an agent that cannot
// take a message mid-turn (Codex).
var ErrCannotSteer = errors.New("this agent cannot take a message during its turn")

// ErrBusy is Turn's answer while a turn is running.
var ErrBusy = errors.New("a turn is running")

// ErrClosed is the answer of a run that was closed or whose agent ended.
var ErrClosed = errors.New("the agent run has ended")

// Event is one transcript event made of the agent's output.
type Event struct {
	// Kind is one of the Kind constants.
	Kind string
	// Data holds the kind's fields and no others.
	Data map[string]any
	// SessionID is the agent's session id, from the line the event was
	// made of or the run's, once known.
	SessionID string
}

// Session is what an agent run needs.
type Session struct {
	// Agent is accounts.AgentClaudeCode or accounts.AgentCodex.
	Agent string
	// Model is the model the agent runs.
	Model string
	// SessionID is the agent's session to resume; empty starts a new one.
	SessionID string
	// Credential is what stands for the account's credential in the
	// container: for a Codex subscription the container's auth.json, else
	// unused, since an API key or a Claude Code token is given as its
	// variables' placeholders (CredentialVars). CredentialKind is
	// accounts.KindAPIKey or accounts.KindSubscription.
	Credential     string
	CredentialKind string
	// Env is the environment of the agent, such as the secrets it is
	// given. HOME, PATH and the credential's variables override it.
	Env map[string]string
	// Logger takes the agent's standard error; nil is slog.Default().
	Logger *slog.Logger
	// OnSession, when set, is called with the agent's session id as soon
	// as the run knows a new one, before any event carries it: Claude
	// Code's at Start, Codex's when its turn's thread starts. It must not
	// block on the run.
	OnSession func(id string)
	// MCP is Outpost's MCP server for the agent; a zero URL configures
	// none.
	MCP MCP
	// Guard is what the guard installed for the session: the agent's
	// extra arguments and environment.
	Guard Guard
}

// Guard is the agent's part of the guard: the arguments that set its
// hook and the environment the guard and git's hooks read. The guard's
// variables override the session's own.
type Guard struct {
	Args []string
	Env  map[string]string
}

// MCP is where the agent reaches Outpost's MCP server.
type MCP struct {
	URL           string
	HeadersHelper string
}

// reportSession calls s.OnSession with id, when both are set.
func (s Session) reportSession(id string) {
	if s.OnSession != nil && id != "" {
		s.OnSession(id)
	}
}

// Driver starts an agent's run in a running container.
type Driver interface {
	// Start starts the agent for the session in the container. Every exec
	// it makes runs as User in Workdir with HOME at Home.
	Start(ctx context.Context, eng engine.Engine, containerID string, s Session) (Run, error)
}

// Run is one agent run of a session.
type Run interface {
	// Turn starts the next turn with the message text; ErrBusy while a
	// turn is running, ErrClosed once the run has ended.
	Turn(text string) error
	// Send writes the message text to the agent during the current turn,
	// or starts a turn with it when none is running; ErrCannotSteer for an
	// agent that cannot take it mid-turn.
	Send(text string) error
	// Events gives the run's events in the order the agent wrote them. It
	// is closed when the run has ended.
	Events() <-chan Event
	// Wait waits for the run to end: Claude Code's process ended, or the
	// run was closed. It answers the agent's exit when it was not Close's
	// doing.
	Wait() error
	// Close ends the run, killing the agent's exec. Nothing is written for
	// an agent it ended.
	Close()
	// SetCredential makes the next turn run on the credential of the kind
	// (another member's account). An agent that starts a process per turn
	// (codex) takes it for its next exec; Claude Code, whose process runs
	// across turns, ignores it: the runner starts it again instead.
	SetCredential(kind, credential string) error
}

// For returns the driver of the named agent.
func For(agent string) (Driver, error) {
	switch agent {
	case accounts.AgentClaudeCode:
		return ClaudeCode, nil
	case accounts.AgentCodex:
		return Codex, nil
	}
	return nil, fmt.Errorf("no driver for the agent %q", agent)
}

// env is the environment of an agent exec: the session's, then the
// credential's variables, then HOME and PATH.
func env(s Session, credential map[string]string) map[string]string {
	out := maps.Clone(s.Env)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, s.Guard.Env)
	maps.Copy(out, credential)
	out["HOME"] = Home
	out["PATH"] = Path
	return out
}

func logger(s Session) *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// notice is a notice event holding text.
func notice(text, sessionID string) Event {
	return Event{Kind: KindNotice, Data: map[string]any{"text": text}, SessionID: sessionID}
}

// exitNotice is the notice of an agent that exited without a result.
func exitNotice(code int, stderr []string, sessionID string) Event {
	text := fmt.Sprintf("the agent exited without a result: exit code %d", code)
	if len(stderr) > 0 {
		text += "\n" + strings.Join(stderr, "\n")
	}
	return notice(text, sessionID)
}

// emitter delivers a run's events until the run is closed, after which
// they are dropped, so that no reader is left blocked.
type emitter struct {
	events    chan Event
	closing   chan struct{}
	closeOnce sync.Once
}

func newEmitter() *emitter {
	return &emitter{events: make(chan Event, 64), closing: make(chan struct{})}
}

func (e *emitter) emit(ev Event) {
	select {
	case <-e.closing:
		return
	default:
	}
	select {
	case e.events <- ev:
	case <-e.closing:
	}
}

// close marks the run closed by its owner; it reports whether this call
// did.
func (e *emitter) close() bool {
	did := false
	e.closeOnce.Do(func() { close(e.closing); did = true })
	return did
}

func (e *emitter) isClosing() bool {
	select {
	case <-e.closing:
		return true
	default:
		return false
	}
}

// eachLine calls fn with each line of r, without its line break; blank
// lines are skipped. Lines have no length limit.
func eachLine(r io.Reader, fn func(line []byte)) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := strings.TrimRight(string(line), "\r\n"); strings.TrimSpace(trimmed) != "" {
			fn([]byte(trimmed))
		}
		if err != nil {
			return
		}
	}
}

// stderrTail logs each line of an agent's standard error and keeps the
// last StderrLines of them.
type stderrTail struct {
	mu    sync.Mutex
	lines []string
}

func (t *stderrTail) read(r io.Reader, log *slog.Logger, agent string) {
	if r == nil {
		return
	}
	eachLine(r, func(line []byte) {
		log.Info("agent standard error", "agent", agent, "line", string(line))
		t.mu.Lock()
		t.lines = append(t.lines, string(line))
		if len(t.lines) > StderrLines {
			t.lines = t.lines[len(t.lines)-StderrLines:]
		}
		t.mu.Unlock()
	})
}

func (t *stderrTail) last() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.lines...)
}

// CredentialVars are the variables that give the agent a credential of
// the kind: none for a Codex subscription, which is a file.
func CredentialVars(agentName, kind string) []string {
	switch {
	case agentName == accounts.AgentClaudeCode && kind == accounts.KindAPIKey:
		return []string{"ANTHROPIC_API_KEY"}
	case agentName == accounts.AgentClaudeCode && kind == accounts.KindSubscription:
		return []string{"CLAUDE_CODE_OAUTH_TOKEN"}
	case agentName == accounts.AgentCodex && kind == accounts.KindAPIKey:
		return []string{"OPENAI_API_KEY", "CODEX_API_KEY"}
	}
	return nil
}

// placeholders is the environment that gives each variable its
// placeholder, named prefix and the variable.
func placeholders(vars []string, prefix string) map[string]string {
	env := make(map[string]string, len(vars))
	for _, v := range vars {
		env[v] = intercept.Placeholder(prefix + v)
	}
	return env
}
