package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/engine"
)

// ClaudeCode is the driver of Claude Code: one exec per session of
// `claude -p` reading stream-json messages on standard input and writing
// stream-json lines.
var ClaudeCode Driver = claudeDriver{}

type claudeDriver struct{}

// claudeCredential is the environment that gives Claude Code its
// credential: the placeholder of its variable, which the egress proxy
// answers with the credential.
func claudeCredential(s Session) (map[string]string, error) {
	return ClaudeCredentialEnv(s.CredentialKind, "")
}

// ClaudeCredentialEnv is the environment that gives Claude Code a
// credential of the kind: its variable set to the placeholder named
// prefix and the variable.
func ClaudeCredentialEnv(kind, prefix string) (map[string]string, error) {
	if kind == "" {
		return nil, nil
	}
	vars := CredentialVars(accounts.AgentClaudeCode, kind)
	if vars == nil {
		return nil, fmt.Errorf("unknown credential kind %q", kind)
	}
	return placeholders(vars, prefix), nil
}

// Start runs `claude -p --input-format stream-json --output-format
// stream-json --verbose --permission-mode bypassPermissions --model <model>`
// (without --model for an empty model)
// with --session-id <a new uuid>, or --resume <s.SessionID>, and, when
// the session has an MCP server, --mcp-config naming it, and the
// guard's arguments.
func (claudeDriver) Start(ctx context.Context, eng engine.Engine, containerID string, s Session) (Run, error) {
	cred, err := claudeCredential(s)
	if err != nil {
		return nil, err
	}
	sessionArgs := []string{"--resume", s.SessionID}
	sessionID := s.SessionID
	if sessionID == "" {
		sessionID = uuid.NewString()
		sessionArgs = []string{"--session-id", sessionID}
	}
	cmd := []string{"claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "bypassPermissions"}
	if s.Model != "" {
		// No model runs claude-code's default.
		cmd = append(cmd, "--model", s.Model)
	}
	if s.MCP.URL != "" {
		cmd = append(cmd, "--mcp-config", ClaudeMCPConfig(s.MCP))
	}
	cmd = append(cmd, s.Guard.Args...)
	cmd = append(cmd, sessionArgs...)
	proc, err := eng.Exec(ctx, containerID, engine.ExecSpec{Cmd: cmd, Env: env(s, cred), Workdir: Workdir, User: User})
	if err != nil {
		return nil, fmt.Errorf("starting claude: %w", err)
	}
	r := &claudeRun{proc: proc, emitter: newEmitter(), session: s, sessionID: sessionID, done: make(chan struct{})}
	if s.SessionID == "" {
		s.reportSession(sessionID)
	}
	go r.read(s)
	return r, nil
}

type claudeRun struct {
	*emitter
	proc    engine.Proc
	session Session
	done    chan struct{} // closed when the agent has ended and its events with it

	writeMu sync.Mutex // orders the writes to standard input

	mu        sync.Mutex
	sessionID string
	turn      bool // a turn is running: a message was written and its result not read
	ended     bool
	waitErr   error
}

// read maps the agent's lines to events until its output ends, then
// notes an exit without a result and closes the events.
func (r *claudeRun) read(s Session) {
	var tail stderrTail
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		tail.read(r.proc.Stderr(), logger(s), s.Agent)
	}()
	eachLine(r.proc.Stdout(), func(line []byte) {
		for _, ev := range r.mapLine(line) {
			if ev.Kind == KindResult {
				r.mu.Lock()
				r.turn = false
				r.mu.Unlock()
			}
			r.emit(ev)
		}
	})
	<-stderrDone
	code, err := r.proc.Wait()
	r.mu.Lock()
	r.ended = true
	inTurn := r.turn
	sessionID := r.sessionID
	switch {
	case r.isClosing():
	case err != nil:
		r.waitErr = fmt.Errorf("waiting for claude: %w", err)
	case code != 0:
		r.waitErr = fmt.Errorf("claude exited: exit code %d", code)
	}
	r.mu.Unlock()
	if inTurn && err == nil && !r.isClosing() {
		r.emit(exitNotice(code, tail.last(), sessionID))
	}
	close(r.events)
	close(r.done)
}

// claudeLine is what the mapping reads of a stream-json line.
type claudeLine struct {
	Type      string  `json:"type"`
	Subtype   string  `json:"subtype"`
	SessionID string  `json:"session_id"`
	IsError   bool    `json:"is_error"`
	Duration  float64 `json:"duration_ms"`
	// Usage is a result's token usage.
	Usage *struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// claudeBlock is one block of a message's content.
type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

// mapLine maps one line: the system init line gives the session id, each
// assistant text block an agent event, each tool_use block a tool call,
// each user tool_result block a tool result, a result line a result. The
// other system lines and the rate_limit_event and stream_event lines carry
// no work and make nothing; a line that is not JSON, or of another type,
// is a notice holding it.
func (r *claudeRun) mapLine(raw []byte) []Event {
	var ln claudeLine
	if err := json.Unmarshal(raw, &ln); err != nil || ln.Type == "" {
		return []Event{notice(string(raw), r.currentSession())}
	}
	r.mu.Lock()
	changed := ln.Type == "system" && ln.Subtype == "init" && ln.SessionID != "" && ln.SessionID != r.sessionID
	if changed {
		r.sessionID = ln.SessionID
	}
	sessionID := r.sessionID
	r.mu.Unlock()
	if changed {
		r.session.reportSession(sessionID)
	}
	if ln.SessionID != "" {
		sessionID = ln.SessionID
	}
	event := func(kind string, data map[string]any) Event {
		return Event{Kind: kind, Data: data, SessionID: sessionID}
	}
	switch ln.Type {
	case "system", "rate_limit_event", "stream_event":
		return nil
	case "result":
		data := map[string]any{"is_error": ln.IsError, "subtype": ln.Subtype, "duration_ms": int64(ln.Duration)}
		if ln.Usage != nil {
			data["usage"] = map[string]any{"input_tokens": ln.Usage.InputTokens, "output_tokens": ln.Usage.OutputTokens}
		}
		return []Event{event(KindResult, data)}
	case "assistant", "user":
		var blocks []claudeBlock
		if ln.Message == nil || json.Unmarshal(ln.Message.Content, &blocks) != nil {
			if ln.Type == "user" {
				// A user line of text is a message of a person, which
				// the runner records itself.
				return nil
			}
			return []Event{notice(string(raw), sessionID)}
		}
		var out []Event
		for _, b := range blocks {
			switch {
			case ln.Type == "assistant" && b.Type == "text" && b.Text != "":
				out = append(out, event(KindAgent, map[string]any{"text": b.Text}))
			case ln.Type == "assistant" && b.Type == "tool_use":
				var input any
				_ = json.Unmarshal(b.Input, &input)
				out = append(out, event(KindTool, map[string]any{"name": b.Name, "input": input}))
			case ln.Type == "user" && b.Type == "tool_result":
				out = append(out, event(KindTool, map[string]any{"tool_use_id": b.ToolUseID, "output": resultText(b.Content)}))
			}
		}
		return out
	}
	return []Event{notice(string(raw), sessionID)}
}

// resultText is a tool result's content: a string, or the text of its
// text blocks, one per line.
func resultText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []claudeBlock
	if json.Unmarshal(content, &blocks) != nil {
		return string(content)
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (r *claudeRun) currentSession() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionID
}

// userLine is the stream-json line of a message on Claude Code's standard
// input.
type userLine struct {
	Type    string `json:"type"`
	Message struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

func (r *claudeRun) write(text string) error {
	var ln userLine
	ln.Type = "user"
	ln.Message.Role = "user"
	ln.Message.Content = []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "text", Text: text}}
	data, err := json.Marshal(ln)
	if err != nil {
		return err
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if _, err := r.proc.Stdin().Write(append(data, '\n')); err != nil {
		return fmt.Errorf("writing to claude: %w", err)
	}
	return nil
}

// begin marks a turn running; steer allows one that is.
func (r *claudeRun) begin(steer bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.ended || r.isClosing():
		return ErrClosed
	case r.turn && !steer:
		return ErrBusy
	}
	r.turn = true
	return nil
}

func (r *claudeRun) Turn(text string) error {
	if err := r.begin(false); err != nil {
		return err
	}
	return r.write(text)
}

// SetCredential does nothing: Claude Code switches accounts by a restart.
func (r *claudeRun) SetCredential(string, string) error { return nil }

func (r *claudeRun) Send(text string) error {
	if err := r.begin(true); err != nil {
		return err
	}
	return r.write(text)
}

func (r *claudeRun) Events() <-chan Event { return r.events }

func (r *claudeRun) Wait() error {
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waitErr
}

func (r *claudeRun) Close() {
	if !r.close() {
		return
	}
	_ = r.proc.Kill()
	_ = r.proc.Stdin().Close()
}

// ClaudeMCPConfig is the --mcp-config of m: the server outpost of type
// http at m.URL, whose headers m.HeadersHelper prints.
func ClaudeMCPConfig(m MCP) string {
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"outpost": map[string]any{"type": "http", "url": m.URL, "headersHelper": m.HeadersHelper},
	}})
	return string(b)
}
