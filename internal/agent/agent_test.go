package agent_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
)

// playFunc is what an exec of a playEngine does: it reads the exec's
// standard input and writes its output, and returns its exit code. n counts
// the engine's execs from 0.
type playFunc func(n int, spec engine.ExecSpec, stdin *bufio.Reader, stdout, stderr io.Writer) int

// playEngine is an engine whose execs run a playFunc in place of a
// command, recording each exec's spec. Only Exec is implemented.
type playEngine struct {
	engine.Engine
	play playFunc

	mu    sync.Mutex
	execs []engine.ExecSpec
}

func newPlayEngine(play playFunc) *playEngine { return &playEngine{play: play} }

func (e *playEngine) Exec(_ context.Context, _ string, spec engine.ExecSpec) (engine.Proc, error) {
	e.mu.Lock()
	n := len(e.execs)
	e.execs = append(e.execs, spec)
	e.mu.Unlock()
	p := &playProc{done: make(chan struct{})}
	// Standard input is an OS pipe, which holds what is written to it
	// until it is read, as a container's does.
	var err error
	if p.stdinR, p.stdinW, err = os.Pipe(); err != nil {
		return nil, err
	}
	p.stdoutR, p.stdoutW = io.Pipe()
	stderr := io.Writer(p.stdoutW)
	if !spec.MergeStderr {
		p.stderrR, p.stderrW = io.Pipe()
		stderr = p.stderrW
	}
	go func() {
		code := e.play(n, spec, bufio.NewReader(p.stdinR), p.stdoutW, stderr)
		p.mu.Lock()
		if p.killed {
			code = 137
		}
		p.code = code
		p.mu.Unlock()
		_ = p.stdoutW.Close()
		if p.stderrW != nil {
			_ = p.stderrW.Close()
		}
		_ = p.stdinR.Close()
		close(p.done)
	}()
	return p, nil
}

// specs returns the spec of every exec so far.
func (e *playEngine) specs() []engine.ExecSpec {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]engine.ExecSpec(nil), e.execs...)
}

type playProc struct {
	stdinR, stdinW   *os.File
	stdoutR, stderrR *io.PipeReader
	stdoutW, stderrW *io.PipeWriter
	done             chan struct{}

	mu     sync.Mutex
	killed bool
	code   int
}

var errKilled = errors.New("killed")

func (p *playProc) Stdin() io.WriteCloser { return p.stdinW }
func (p *playProc) Stdout() io.Reader     { return p.stdoutR }
func (p *playProc) Stderr() io.Reader {
	if p.stderrR == nil {
		return nil
	}
	return p.stderrR
}
func (p *playProc) Wait() (int, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, nil
}
func (p *playProc) Resize(int, int) error { return errors.New("no terminal") }
func (p *playProc) Kill() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	_ = p.stdinR.Close()
	_ = p.stdoutW.CloseWithError(errKilled)
	if p.stderrW != nil {
		_ = p.stderrW.CloseWithError(errKilled)
	}
	return nil
}

// readTestdata returns a file of testdata.
func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// untilResult reads the run's events up to and including the first result.
func untilResult(t *testing.T, run agent.Run) []agent.Event {
	t.Helper()
	var events []agent.Event
	timeout := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-run.Events():
			if !ok {
				t.Fatalf("the events ended before a result; so far %s", describe(events))
			}
			events = append(events, ev)
			if ev.Kind == agent.KindResult {
				return events
			}
		case <-timeout:
			t.Fatalf("no result in time; so far %s", describe(events))
		}
	}
}

// describe renders events as "<kind> <data as JSON>" lines; JSON sorts the
// data's keys, so equal events render alike.
func describe(events []agent.Event) string {
	lines := make([]string, len(events))
	for i, ev := range events {
		data, _ := json.Marshal(ev.Data)
		lines[i] = ev.Kind + " " + string(data)
	}
	return strings.Join(lines, "\n")
}

// measured checks that a result's duration_ms is a measured number and
// sets it to 0, so that the event compares with an expected one.
func measured(t *testing.T, ev *agent.Event) {
	t.Helper()
	data, _ := json.Marshal(ev.Data["duration_ms"])
	var ms float64
	if err := json.Unmarshal(data, &ms); err != nil || ms < 0 {
		t.Fatalf("the result's duration_ms is %s, want a measured number of milliseconds", data)
	}
	ev.Data["duration_ms"] = 0
}

func startRun(t *testing.T, d agent.Driver, eng engine.Engine, s agent.Session) agent.Run {
	t.Helper()
	run, err := d.Start(context.Background(), eng, "container-1", s)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(run.Close)
	return run
}

var (
	claudeSession = agent.Session{Agent: "claude-code", Model: "haiku", Credential: "sk-ant-test", CredentialKind: "api_key"}
	codexSession  = agent.Session{Agent: "codex", Model: "gpt-5", Credential: "sk-test", CredentialKind: "api_key"}
)

// playClaude plays output after the first line on standard input, then
// waits for its input to end, as Claude Code waits for the next message.
func playClaude(output []byte) playFunc {
	return func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
		if _, err := stdin.ReadString('\n'); err != nil {
			return 1
		}
		if _, err := stdout.Write(output); err != nil {
			return 1
		}
		_, _ = io.Copy(io.Discard, stdin)
		return 0
	}
}

// playCodex plays output once its standard input has ended, as codex exec
// reads piped input before its turn starts.
func playCodex(output []byte) playFunc {
	return func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
		_, _ = io.Copy(io.Discard, stdin)
		if _, err := stdout.Write(output); err != nil {
			return 1
		}
		return 0
	}
}

func TestMapping_RecordedOutput(t *testing.T) {
	t.Run("claude-code", func(t *testing.T) {
		run := startRun(t, agent.ClaudeCode, newPlayEngine(playClaude(readTestdata(t, "claude-2.1.jsonl"))), claudeSession)
		if err := run.Turn("Tell me in one short sentence what you are about to do, then run the shell command: echo hi, then say done"); err != nil {
			t.Fatal(err)
		}
		events := untilResult(t, run)
		want := []agent.Event{
			{Kind: agent.KindAgent, Data: map[string]any{"text": "I'm going to run `echo hi` in the shell."}},
			{Kind: agent.KindTool, Data: map[string]any{"name": "Bash", "input": map[string]any{"command": "echo hi", "description": "Print hi to stdout"}}},
			{Kind: agent.KindTool, Data: map[string]any{"tool_use_id": "toolu_01K5fjQo67uu8LBXAyLnbf5o", "output": "hi"}},
			{Kind: agent.KindAgent, Data: map[string]any{"text": "Ran `echo hi`; it printed `hi`.\n\nDone."}},
			{Kind: agent.KindResult, Data: map[string]any{"is_error": false, "subtype": "success", "duration_ms": 2367,
				"usage": map[string]any{"input_tokens": 4, "output_tokens": 120}}},
		}
		if got, w := describe(events), describe(want); got != w {
			t.Fatalf("events\n%s\nwant\n%s", got, w)
		}
		for _, ev := range events {
			if ev.SessionID != "a8424186-eeaf-48cd-8730-8734cdba19dd" {
				t.Fatalf("event %s carries the session id %q, want the system line's", ev.Kind, ev.SessionID)
			}
		}
	})

	t.Run("codex", func(t *testing.T) {
		run := startRun(t, agent.Codex, newPlayEngine(playCodex(readTestdata(t, "codex.jsonl"))), codexSession)
		if err := run.Turn("Run the shell command: echo hi, then say done"); err != nil {
			t.Fatal(err)
		}
		events := untilResult(t, run)
		measured(t, &events[len(events)-1])
		want := []agent.Event{
			{Kind: agent.KindTool, Data: map[string]any{"name": "shell", "input": "bash -lc 'echo hi'"}},
			{Kind: agent.KindTool, Data: map[string]any{"tool_use_id": "item_1", "output": "hi\n"}},
			{Kind: agent.KindAgent, Data: map[string]any{"text": "Ran `echo hi`; it printed `hi`. Done."}},
			{Kind: agent.KindResult, Data: map[string]any{"is_error": false, "subtype": "success", "duration_ms": 0}},
		}
		if got, w := describe(events), describe(want); got != w {
			t.Fatalf("events\n%s\nwant\n%s", got, w)
		}
		for _, ev := range events {
			if ev.SessionID != "0199a213-81c0-7800-8aa1-bbab2a035a53" {
				t.Fatalf("event %s carries the session id %q, want the thread id", ev.Kind, ev.SessionID)
			}
		}
	})

	t.Run("a line that is not JSON or of a type not mapped", func(t *testing.T) {
		const odd = `{"type":"surprise","n":1}`
		for _, tc := range []struct {
			name    string
			driver  agent.Driver
			session agent.Session
			play    func([]byte) playFunc
			result  string
		}{
			{"claude-code", agent.ClaudeCode, claudeSession, playClaude,
				`{"type":"result","subtype":"success","is_error":false,"duration_ms":5,"session_id":"s-1"}`},
			{"codex", agent.Codex, codexSession, playCodex,
				`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				output := []byte("not json\n" + odd + "\n" + tc.result + "\n")
				run := startRun(t, tc.driver, newPlayEngine(tc.play(output)), tc.session)
				if err := run.Turn("hello"); err != nil {
					t.Fatal(err)
				}
				events := untilResult(t, run)
				if len(events) != 3 {
					t.Fatalf("events\n%s\nwant two notices and the result", describe(events))
				}
				want := []agent.Event{
					{Kind: agent.KindNotice, Data: map[string]any{"text": "not json"}},
					{Kind: agent.KindNotice, Data: map[string]any{"text": odd}},
				}
				if got, w := describe(events[:2]), describe(want); got != w {
					t.Fatalf("events\n%s\nwant\n%s", got, w)
				}
				if events[2].Data["is_error"] != false {
					t.Fatalf("the run did not go on to its result: %s", describe(events[2:]))
				}
			})
		}
	})

	t.Run("the claude driver writes each message as one user line", func(t *testing.T) {
		lines := make(chan string, 2)
		eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
			for {
				line, err := stdin.ReadString('\n')
				if err != nil {
					return 0
				}
				lines <- line
				if _, err := io.WriteString(stdout, `{"type":"result","subtype":"success","is_error":false,"duration_ms":1,"session_id":"s-1"}`+"\n"); err != nil {
					return 1
				}
			}
		})
		run := startRun(t, agent.ClaudeCode, eng, claudeSession)
		for _, text := range []string{"hello", "two\nlines with \"quotes\" <and> & é"} {
			if err := run.Turn(text); err != nil {
				t.Fatal(err)
			}
			untilResult(t, run)
			line := <-lines
			body, ok := strings.CutSuffix(line, "\n")
			if !ok || strings.Contains(body, "\n") {
				t.Fatalf("the message was written as %q, not as one line", line)
			}
			var got any
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("the line %q is not JSON: %v", body, err)
			}
			want := map[string]any{"type": "user", "message": map[string]any{
				"role": "user", "content": []any{map[string]any{"type": "text", "text": text}},
			}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("the line %s, want exactly %v", body, want)
			}
		}
	})

	t.Run("the fake agent takes the driver's line and refuses any other", func(t *testing.T) {
		l := enginetest.New()
		t.Cleanup(func() { _ = l.Close() })
		l.PathDirs(agenttest.Install(t))
		ctx := context.Background()
		if _, err := l.EnsureVolume(ctx, "outpost-task-1"); err != nil {
			t.Fatal(err)
		}
		id, err := l.Start(ctx, engine.ContainerSpec{Name: "outpost-task-1", Image: "img", Volumes: map[string]string{"outpost-task-1": "/outpost"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(l.VolumeDir("outpost-task-1"), "repo"), 0o755); err != nil {
			t.Fatal(err)
		}

		run, err := agent.ClaudeCode.Start(ctx, l, id, claudeSession)
		if err != nil {
			t.Fatal(err)
		}
		defer run.Close()
		if err := run.Turn("hello"); err != nil {
			t.Fatal(err)
		}
		events := untilResult(t, run)
		if got, want := events[len(events)-1].Data["is_error"], false; got != want {
			t.Fatalf("the fake agent answered the driver's line with\n%s", describe(events))
		}
		if events[0].Kind != agent.KindAgent || events[0].Data["text"] != "echo: hello" {
			t.Fatalf("the fake agent's answer\n%s\nwant echo: hello first", describe(events))
		}

		proc, err := l.Exec(ctx, id, engine.ExecSpec{
			Cmd: []string{"claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
				"--permission-mode", "bypassPermissions", "--model", "haiku", "--session-id", "7d3c1a52-55a4-4f0b-9b52-0d1c6a7a3f10"},
			Env:         map[string]string{"HOME": agent.Home},
			Workdir:     agent.Workdir,
			MergeStderr: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(proc.Stdin(), `{"type":"user","message":{"role":"user","content":"hello"}}`+"\n"); err != nil {
			t.Fatal(err)
		}
		_ = proc.Stdin().Close()
		refused := false
		sc := bufio.NewScanner(proc.Stdout())
		for sc.Scan() {
			var line struct {
				Type    string `json:"type"`
				IsError bool   `json:"is_error"`
			}
			if json.Unmarshal(sc.Bytes(), &line) == nil && line.Type == "result" && line.IsError {
				refused = true
			}
		}
		_, _ = proc.Wait()
		if !refused {
			t.Fatal("the fake agent took a user line of another shape without an is_error result")
		}
	})
}

// sessionIDs collects the ids a run reports through Session.OnSession.
type sessionIDs struct {
	mu  sync.Mutex
	ids []string
	got chan struct{}
}

func newSessionIDs() *sessionIDs { return &sessionIDs{got: make(chan struct{}, 8)} }

func (s *sessionIDs) report(id string) {
	s.mu.Lock()
	s.ids = append(s.ids, id)
	s.mu.Unlock()
	s.got <- struct{}{}
}

func (s *sessionIDs) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ids)
}

func TestSession_IDReportedOnceKnown(t *testing.T) {
	t.Run("claude code, at start", func(t *testing.T) {
		ids := newSessionIDs()
		s := claudeSession
		s.OnSession = ids.report
		eng := newPlayEngine(answerEach)
		startRun(t, agent.ClaudeCode, eng, s)
		got := ids.all()
		cmd := eng.specs()[0].Cmd
		if len(got) != 1 || got[0] != cmd[len(cmd)-1] {
			t.Fatalf("reported %q before any turn, want the new session's id %q", got, cmd[len(cmd)-1])
		}
	})
	t.Run("codex, at thread.started, before the turn ends", func(t *testing.T) {
		ids := newSessionIDs()
		s := codexSession
		s.OnSession = ids.report
		release := make(chan struct{})
		eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
			_, _ = io.Copy(io.Discard, stdin)
			_, _ = io.WriteString(stdout, `{"type":"thread.started","thread_id":"thread-1"}`+"\n")
			<-release
			return 0
		})
		defer close(release)
		run := startRun(t, agent.Codex, eng, s)
		if len(ids.all()) != 0 {
			t.Fatalf("reported %q before a turn, want nothing", ids.all())
		}
		if err := run.Turn("hi"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ids.got:
		case <-time.After(5 * time.Second):
			t.Fatal("no session id was reported while the turn runs")
		}
		if got := ids.all(); !slices.Equal(got, []string{"thread-1"}) {
			t.Fatalf("reported %q, want the thread id", got)
		}
	})
}
