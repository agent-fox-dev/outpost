package agent_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
)

const codexTurn = `{"type":"thread.started","thread_id":"thread-1"}` + "\n" +
	`{"type":"turn.started"}` + "\n" +
	`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"ok"}}` + "\n" +
	`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}` + "\n"

func TestCodex_OneExecPerTurn(t *testing.T) {
	eng := newPlayEngine(playCodex([]byte(codexTurn)))
	run := startRun(t, agent.Codex, eng, codexSession)
	for _, text := range []string{"first", "-second"} {
		if err := run.Turn(text); err != nil {
			t.Fatal(err)
		}
		for _, ev := range untilResult(t, run) {
			if ev.SessionID != "thread-1" {
				t.Fatalf("event %s carries the session id %q, want the thread id", ev.Kind, ev.SessionID)
			}
		}
	}
	specs := eng.specs()
	if len(specs) != 2 {
		t.Fatalf("%d execs for two turns, want one per turn", len(specs))
	}
	flags := []string{"--json", "--dangerously-bypass-approvals-and-sandbox", "--model", "gpt-5", "--"}
	want := [][]string{
		append(append([]string{"codex", "exec"}, flags...), "first"),
		append(append([]string{"codex", "exec", "resume", "thread-1"}, flags...), "-second"),
	}
	for i, spec := range specs {
		if !slices.Equal(spec.Cmd, want[i]) {
			t.Fatalf("turn %d ran %q, want %q", i+1, spec.Cmd, want[i])
		}
		if spec.User != "1000:1000" || spec.Workdir != "/outpost/repo" {
			t.Fatalf("exec as %q in %q, want 1000:1000 in /outpost/repo", spec.User, spec.Workdir)
		}
		if spec.Env["HOME"] != "/outpost/home" || spec.Env["PATH"] != agent.Path || spec.Env["OPENAI_API_KEY"] != "outpost:credential:OPENAI_API_KEY" ||
			spec.Env["CODEX_API_KEY"] != "outpost:credential:CODEX_API_KEY" {
			t.Fatalf("environment %v, want HOME, PATH and the API key's placeholders", spec.Env)
		}
		for k, v := range spec.Env {
			if strings.Contains(v, "sk-test") {
				t.Fatalf("the exec holds the API key in %s", k)
			}
		}
	}
}

func TestCodex_ResumesItsSession(t *testing.T) {
	eng := newPlayEngine(playCodex([]byte(codexTurn)))
	s := codexSession
	s.SessionID = "thread-0"
	run := startRun(t, agent.Codex, eng, s)
	if err := run.Turn("again"); err != nil {
		t.Fatal(err)
	}
	untilResult(t, run)
	if cmd := eng.specs()[0].Cmd; !slices.Equal(cmd[:4], []string{"codex", "exec", "resume", "thread-0"}) {
		t.Fatalf("the first turn of a known session ran %q, want exec resume thread-0", cmd)
	}
}

func TestCodex_CannotBeSteered(t *testing.T) {
	release := make(chan struct{})
	eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
		_, _ = io.Copy(io.Discard, stdin)
		<-release
		_, _ = io.WriteString(stdout, codexTurn)
		return 0
	})
	run := startRun(t, agent.Codex, eng, codexSession)
	if err := run.Turn("work"); err != nil {
		t.Fatal(err)
	}
	if err := run.Send("steer"); !errors.Is(err, agent.ErrCannotSteer) {
		t.Fatalf("Send during a codex turn: %v, want ErrCannotSteer", err)
	}
	if err := run.Turn("more"); !errors.Is(err, agent.ErrBusy) {
		t.Fatalf("Turn during a codex turn: %v, want ErrBusy", err)
	}
	close(release)
	untilResult(t, run)
	// With no turn running, Send starts one.
	if err := run.Send("idle"); err != nil {
		t.Fatal(err)
	}
	untilResult(t, run)
	if n := len(eng.specs()); n != 2 {
		t.Fatalf("%d execs, want the turn and the one Send started", n)
	}
}

func TestCodex_FailedTurns(t *testing.T) {
	t.Run("turn.failed and error lines", func(t *testing.T) {
		output := `{"type":"thread.started","thread_id":"thread-1"}` + "\n" +
			`{"type":"turn.started"}` + "\n" +
			`{"type":"error","message":"Reconnecting... 1/5"}` + "\n" +
			`{"type":"turn.failed","error":{"message":"unexpected status 401 Unauthorized"}}` + "\n"
		run := startRun(t, agent.Codex, newPlayEngine(playCodex([]byte(output))), codexSession)
		if err := run.Turn("hello"); err != nil {
			t.Fatal(err)
		}
		events := untilResult(t, run)
		measured(t, &events[len(events)-1])
		want := []agent.Event{
			{Kind: agent.KindNotice, Data: map[string]any{"text": "Reconnecting... 1/5"}},
			{Kind: agent.KindResult, Data: map[string]any{"is_error": true, "subtype": "error", "duration_ms": 0}},
		}
		if got, w := describe(events), describe(want); got != w {
			t.Fatalf("events\n%s\nwant\n%s", got, w)
		}
	})
	t.Run("an exec that ends without a result", func(t *testing.T) {
		eng := newPlayEngine(func(_ int, _ engine.ExecSpec, stdin *bufio.Reader, _, stderr io.Writer) int {
			_, _ = io.Copy(io.Discard, stdin)
			fmt.Fprintln(stderr, "Error: Not logged in.")
			return 1
		})
		run := startRun(t, agent.Codex, eng, codexSession)
		if err := run.Turn("hello"); err != nil {
			t.Fatal(err)
		}
		events := untilResult(t, run)
		measured(t, &events[len(events)-1])
		want := []agent.Event{
			{Kind: agent.KindNotice, Data: map[string]any{"text": "the agent exited without a result: exit code 1\nError: Not logged in."}},
			{Kind: agent.KindResult, Data: map[string]any{"is_error": true, "subtype": "error", "duration_ms": 0}},
		}
		if got, w := describe(events), describe(want); got != w {
			t.Fatalf("events\n%s\nwant\n%s", got, w)
		}
	})
}

func TestCodex_MCPAndFileChanges(t *testing.T) {
	output := `{"type":"thread.started","thread_id":"thread-1"}` + "\n" +
		`{"type":"item.started","item":{"id":"item_1","type":"mcp_tool_call","server":"outpost","tool":"wait_for_ci","arguments":{"branch":"outpost/1"},"status":"in_progress"}}` + "\n" +
		`{"type":"item.updated","item":{"id":"item_2","type":"todo_list","items":[{"text":"a","completed":false}]}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_1","type":"mcp_tool_call","server":"outpost","tool":"wait_for_ci","arguments":{"branch":"outpost/1"},"result":{"content":[{"type":"text","text":"green"}]},"status":"completed"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_3","type":"file_change","changes":[{"path":"a.go","kind":"update"},{"path":"b.go","kind":"add"}],"status":"completed"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_4","type":"web_search","query":"go"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}` + "\n"
	run := startRun(t, agent.Codex, newPlayEngine(playCodex([]byte(output))), codexSession)
	if err := run.Turn("hello"); err != nil {
		t.Fatal(err)
	}
	events := untilResult(t, run)
	measured(t, &events[len(events)-1])
	want := []agent.Event{
		{Kind: agent.KindTool, Data: map[string]any{"name": "outpost.wait_for_ci", "input": map[string]any{"branch": "outpost/1"}}},
		{Kind: agent.KindTool, Data: map[string]any{"tool_use_id": "item_1", "output": "green"}},
		{Kind: agent.KindNotice, Data: map[string]any{"text": "files changed: a.go, b.go"}},
		{Kind: agent.KindResult, Data: map[string]any{"is_error": false, "subtype": "success", "duration_ms": 0}},
	}
	if got, w := describe(events), describe(want); got != w {
		t.Fatalf("events\n%s\nwant\n%s", got, w)
	}
}

func TestCodex_SubscriptionWritesAuthJSON(t *testing.T) {
	l := enginetest.New()
	t.Cleanup(func() { _ = l.Close() })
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
	s := codexSession
	s.Credential, s.CredentialKind = `{"tokens":{"access_token":"at"}}`, "subscription"
	run, err := agent.Codex.Start(ctx, l, id, s)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	path := filepath.Join(l.VolumeDir("outpost-task-1"), "home", ".codex", "auth.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("auth.json has mode %v, want 0600", info.Mode().Perm())
	}
	if data, _ := os.ReadFile(path); string(data) != s.Credential {
		t.Fatalf("auth.json holds %q, want the credential", data)
	}
	for _, e := range l.Execs() {
		if e.User != "1000:1000" {
			t.Fatalf("an exec ran as %q, want 1000:1000", e.User)
		}
		for _, v := range e.Env {
			if strings.Contains(v, "access_token") {
				t.Fatal("the subscription credential was passed in the environment")
			}
		}
	}
}

func TestCodex_ALastTurnThatLingersIsKilled(t *testing.T) {
	t.Cleanup(agent.SetLingerTimeout(200 * time.Millisecond))
	eng := newPlayEngine(func(n int, _ engine.ExecSpec, stdin *bufio.Reader, stdout, _ io.Writer) int {
		_, _ = io.Copy(io.Discard, stdin)
		if _, err := io.WriteString(stdout, codexTurn); err != nil {
			return 1
		}
		if n > 0 {
			return 0
		}
		// The first turn's codex writes its result and does not exit
		// until it is killed, when its input is closed.
		for {
			if _, err := stdin.ReadByte(); !errors.Is(err, io.EOF) {
				return 0
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	run := startRun(t, agent.Codex, eng, codexSession)
	if err := run.Turn("first"); err != nil {
		t.Fatal(err)
	}
	untilResult(t, run)
	turned := make(chan error, 1)
	go func() { turned <- run.Turn("second") }()
	select {
	case err := <-turned:
		if err != nil {
			t.Fatalf("the second turn: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second turn still waits for the first turn's codex")
	}
	untilResult(t, run)
	if len(eng.specs()) != 2 {
		t.Fatalf("%d execs, want the second turn's after the first", len(eng.specs()))
	}
}
