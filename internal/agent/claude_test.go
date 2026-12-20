package agent_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// answerEach answers every line on standard input with an agent line and
// a result, as a Claude Code turn would.
func answerEach(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
	for {
		if _, err := stdin.ReadString('\n'); err != nil {
			return 0
		}
		_, err := io.WriteString(stdout,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]},"session_id":"s-1"}`+"\n"+
				`{"type":"result","subtype":"success","is_error":false,"duration_ms":1,"session_id":"s-1"}`+"\n")
		if err != nil {
			return 1
		}
	}
}

func TestClaude_OneExecPerSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		session   agent.Session
		credVar   string
		sessionID func(t *testing.T, args []string)
	}{
		{"a new session with an API key", claudeSession, "ANTHROPIC_API_KEY", func(t *testing.T, args []string) {
			if len(args) != 2 || args[0] != "--session-id" || !uuidPattern.MatchString(args[1]) {
				t.Fatalf("a new session's last arguments %v, want --session-id <uuid>", args)
			}
		}},
		{"a resumed session with a subscription", agent.Session{Agent: "claude-code", Model: "opus", SessionID: "a8424186-eeaf-48cd-8730-8734cdba19dd",
			Credential: "oauth-test", CredentialKind: "subscription", Env: map[string]string{"FOO": "bar", "HOME": "/elsewhere"}},
			"CLAUDE_CODE_OAUTH_TOKEN", func(t *testing.T, args []string) {
				if !slices.Equal(args, []string{"--resume", "a8424186-eeaf-48cd-8730-8734cdba19dd"}) {
					t.Fatalf("a resumed session's last arguments %v, want --resume <its id>", args)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newPlayEngine(answerEach)
			run := startRun(t, agent.ClaudeCode, eng, tc.session)
			for _, text := range []string{"one", "two"} {
				if err := run.Turn(text); err != nil {
					t.Fatal(err)
				}
				untilResult(t, run)
			}
			specs := eng.specs()
			if len(specs) != 1 {
				t.Fatalf("%d execs for two turns, want one", len(specs))
			}
			spec := specs[0]
			head := []string{"claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
				"--permission-mode", "bypassPermissions", "--model", tc.session.Model}
			if len(spec.Cmd) != len(head)+2 || !slices.Equal(spec.Cmd[:len(head)], head) {
				t.Fatalf("command %q, want %q and the session", spec.Cmd, head)
			}
			tc.sessionID(t, spec.Cmd[len(head):])
			if spec.User != "1000:1000" || spec.Workdir != "/outpost/repo" || spec.MergeStderr {
				t.Fatalf("exec as %q in %q (merged %v), want 1000:1000 in /outpost/repo with standard error apart", spec.User, spec.Workdir, spec.MergeStderr)
			}
			// The credential stays on the server: the agent gets its
			// variable's placeholder.
			if spec.Env["HOME"] != "/outpost/home" || spec.Env["PATH"] != agent.Path || spec.Env[tc.credVar] != "outpost:credential:"+tc.credVar {
				t.Fatalf("environment %v, want HOME, PATH and %s's placeholder", spec.Env, tc.credVar)
			}
			for k, v := range spec.Env {
				if strings.Contains(v, tc.session.Credential) || strings.Contains(strings.Join(spec.Cmd, " "), tc.session.Credential) {
					t.Fatalf("the exec holds the credential in %s or its command", k)
				}
			}
			for k, v := range tc.session.Env {
				if k != "HOME" && spec.Env[k] != v {
					t.Fatalf("environment %v lacks the session's %s", spec.Env, k)
				}
			}
		})
	}
}

func TestClaude_TurnsAndSteering(t *testing.T) {
	release := make(chan struct{})
	got := make(chan string, 4)
	eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
		for {
			line, err := stdin.ReadString('\n')
			if err != nil {
				return 0
			}
			got <- line
			if strings.Contains(line, "wait") {
				<-release
			}
			if strings.Contains(line, "steered") {
				continue // answered within the turn it joined
			}
			if _, err := io.WriteString(stdout, `{"type":"result","subtype":"success","is_error":false,"duration_ms":1,"session_id":"s-1"}`+"\n"); err != nil {
				return 1
			}
		}
	})
	run := startRun(t, agent.ClaudeCode, eng, claudeSession)
	if err := run.Turn("wait"); err != nil {
		t.Fatal(err)
	}
	<-got
	if err := run.Turn("another"); !errors.Is(err, agent.ErrBusy) {
		t.Fatalf("Turn during a turn: %v, want ErrBusy", err)
	}
	if err := run.Send("steered"); err != nil {
		t.Fatalf("Send during a turn: %v", err)
	}
	close(release)
	if line := <-got; !strings.Contains(line, "steered") {
		t.Fatalf("the agent read %q during the turn, want the steered message", line)
	}
	untilResult(t, run)
	// With no turn running, Send starts one.
	if err := run.Send("idle"); err != nil {
		t.Fatal(err)
	}
	untilResult(t, run)
	if line := <-got; !strings.Contains(line, "idle") {
		t.Fatalf("the agent read %q, want the message sent while idle", line)
	}
}

func TestClaude_ExitWithoutAResult(t *testing.T) {
	eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, _, stderr io.Writer) int {
		if _, err := stdin.ReadString('\n'); err != nil {
			return 1
		}
		for i := 1; i <= 25; i++ {
			fmt.Fprintf(stderr, "trace %d\n", i)
		}
		return 3
	})
	run := startRun(t, agent.ClaudeCode, eng, claudeSession)
	if err := run.Turn("crash"); err != nil {
		t.Fatal(err)
	}
	var events []agent.Event
	for ev := range run.Events() {
		events = append(events, ev)
	}
	var trace []string
	for i := 6; i <= 25; i++ {
		trace = append(trace, fmt.Sprintf("trace %d", i))
	}
	want := []agent.Event{{Kind: agent.KindNotice, Data: map[string]any{
		"text": "the agent exited without a result: exit code 3\n" + strings.Join(trace, "\n"),
	}}}
	if got, w := describe(events), describe(want); got != w {
		t.Fatalf("events\n%s\nwant\n%s", got, w)
	}
	if err := run.Wait(); err == nil || !strings.Contains(err.Error(), "exit code 3") {
		t.Fatalf("Wait: %v, want the exit code", err)
	}
	if err := run.Turn("again"); !errors.Is(err, agent.ErrClosed) {
		t.Fatalf("Turn after the agent ended: %v, want ErrClosed", err)
	}
}

func TestClaude_CloseKillsTheAgent(t *testing.T) {
	eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, _, _ io.Writer) int {
		_, _ = io.Copy(io.Discard, stdin)
		return 0
	})
	run := startRun(t, agent.ClaudeCode, eng, claudeSession)
	if err := run.Turn("work"); err != nil {
		t.Fatal(err)
	}
	run.Close()
	var events []agent.Event
	for ev := range run.Events() {
		events = append(events, ev)
	}
	if len(events) != 0 {
		t.Fatalf("a run closed by its owner wrote\n%s\nwant nothing", describe(events))
	}
	_ = run.Wait()
}
