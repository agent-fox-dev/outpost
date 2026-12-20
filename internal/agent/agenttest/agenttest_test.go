package agenttest_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
)

// container starts a container on a local engine with the fake agent on
// its PATH and returns the engine, the container and its volume directory.
func container(t *testing.T) (*enginetest.Local, string, string) {
	t.Helper()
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
	dir := l.VolumeDir("outpost-task-1")
	if err := os.MkdirAll(filepath.Join(dir, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	return l, id, dir
}

type line struct {
	Type     string `json:"type"`
	Subtype  string `json:"subtype"`
	IsError  bool   `json:"is_error"`
	Session  string `json:"session_id"`
	ThreadID string `json:"thread_id"`
	Message  struct {
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	} `json:"message"`
	Item struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Output string `json:"aggregated_output"`
	} `json:"item"`
}

func exec(t *testing.T, l *enginetest.Local, id string, cmd ...string) engine.Proc {
	t.Helper()
	p, err := l.Exec(context.Background(), id, engine.ExecSpec{
		Cmd: cmd, Env: map[string]string{"HOME": "/outpost/home", "ANTHROPIC_API_KEY": "sk-test"}, Workdir: "/outpost/repo", User: "1000:1000",
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, p.Stderr()) }()
	return p
}

func send(t *testing.T, p engine.Proc, text string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{
		"role": "user", "content": []any{map[string]any{"type": "text", "text": text}},
	}})
	if _, err := p.Stdin().Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
}

// record reads the fake agent's record.
func record(t *testing.T, dir string) agenttest.Record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "home", "fakeagent.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r agenttest.Record
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("the record %s: %v", data, err)
	}
	return r
}

func TestFakeAgent_Claude(t *testing.T) {
	l, id, dir := container(t)
	const session = "7d3c1a52-55a4-4f0b-9b52-0d1c6a7a3f10"
	args := []string{"claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "bypassPermissions", "--model", "haiku", "--session-id", session}
	p := exec(t, l, id, args...)
	out := bufio.NewScanner(p.Stdout())
	read := func() line {
		t.Helper()
		if !out.Scan() {
			t.Fatalf("the fake agent's output ended: %v", out.Err())
		}
		var ln line
		if err := json.Unmarshal(out.Bytes(), &ln); err != nil {
			t.Fatalf("line %s: %v", out.Bytes(), err)
		}
		return ln
	}

	send(t, p, "sleep 0.5")
	if ln := read(); ln.Type != "system" || ln.Subtype != "init" || ln.Session != session {
		t.Fatalf("first line %+v, want the system init line with the session id", ln)
	}
	time.Sleep(100 * time.Millisecond)
	send(t, p, "steered")
	var texts []string
	for {
		ln := read()
		if ln.Type == "result" {
			if ln.IsError || ln.Session != session {
				t.Fatalf("result %+v", ln)
			}
			break
		}
		for _, c := range ln.Message.Content {
			texts = append(texts, c.Text)
		}
	}
	if !slices.Equal(texts, []string{"echo: sleep 0.5", "echo: steered"}) {
		t.Fatalf("the turn answered %q, want both messages within it", texts)
	}

	send(t, p, "tool echo from-the-tool")
	var kinds []string
	for {
		ln := read()
		if ln.Type == "result" {
			break
		}
		kinds = append(kinds, ln.Type)
		if ln.Type == "assistant" && ln.Message.Content[0].Type == "tool_use" && ln.Message.Content[0].Input["command"] != "echo from-the-tool" {
			t.Fatalf("tool call %+v", ln.Message.Content[0])
		}
	}
	if !slices.Equal(kinds, []string{"assistant", "user", "assistant"}) {
		t.Fatalf("a tool turn wrote %v, want the call, its result and the answer", kinds)
	}
	_ = p.Stdin().Close()
	if code, _ := p.Wait(); code != 0 {
		t.Fatalf("the fake agent exited %d when its input ended", code)
	}

	r := record(t, dir)
	if len(r.Runs) != 1 {
		t.Fatalf("%d runs recorded, want 1", len(r.Runs))
	}
	run := r.Runs[0]
	if run.Agent != "claude" || !slices.Equal(run.Args, args[1:]) || run.Env["ANTHROPIC_API_KEY"] != "sk-test" || run.UID != os.Getuid() {
		t.Fatalf("run recorded as %+v", run)
	}
	if real, _ := filepath.EvalSymlinks(filepath.Join(dir, "repo")); run.Cwd != real && run.Cwd != filepath.Join(dir, "repo") {
		t.Fatalf("cwd %q, want the repository", run.Cwd)
	}
	var got []string
	for _, m := range run.Messages {
		got = append(got, m.Text+" "+map[bool]string{true: "idle", false: "steered"}[m.ResultWritten])
		if m.At.IsZero() {
			t.Fatalf("message %+v has no time", m)
		}
	}
	if want := []string{"sleep 0.5 idle", "steered steered", "tool echo from-the-tool idle"}; !slices.Equal(got, want) {
		t.Fatalf("messages %q, want %q", got, want)
	}

	// The session exists now: it resumes, and a new one of its id is refused.
	again := exec(t, l, id, append(args[:len(args)-2], "--resume", session)...)
	send(t, again, "exit 3")
	_ = again.Stdin().Close()
	_, _ = io.Copy(io.Discard, again.Stdout())
	if code, _ := again.Wait(); code != 3 {
		t.Fatalf("'exit 3' exited %d", code)
	}
	unknown := exec(t, l, id, append(args[:len(args)-2], "--resume", "00000000-0000-4000-8000-000000000000")...)
	_ = unknown.Stdin().Close()
	_, _ = io.Copy(io.Discard, unknown.Stdout())
	if code, _ := unknown.Wait(); code == 0 {
		t.Fatal("resuming a session that does not exist succeeded")
	}
}

func TestFakeAgent_Codex(t *testing.T) {
	l, id, dir := container(t)
	flags := []string{"--json", "--dangerously-bypass-approvals-and-sandbox", "--model", "gpt-5", "--"}
	run := func(cmd ...string) []line {
		t.Helper()
		p := exec(t, l, id, cmd...)
		_ = p.Stdin().Close()
		var lines []line
		sc := bufio.NewScanner(p.Stdout())
		for sc.Scan() {
			var ln line
			if err := json.Unmarshal(sc.Bytes(), &ln); err != nil {
				t.Fatalf("line %s: %v", sc.Bytes(), err)
			}
			lines = append(lines, ln)
		}
		if code, _ := p.Wait(); code != 0 {
			t.Fatalf("%v exited %d", cmd, code)
		}
		return lines
	}
	first := run(append(append([]string{"codex", "exec"}, flags...), "tool echo hi")...)
	var types []string
	for _, ln := range first {
		types = append(types, ln.Type+" "+ln.Item.Type)
	}
	want := []string{"thread.started ", "turn.started ", "item.started command_execution", "item.completed command_execution",
		"item.completed agent_message", "turn.completed "}
	if !slices.Equal(types, want) {
		t.Fatalf("lines %q, want %q", types, want)
	}
	if first[3].Item.Output != "hi\n" || first[4].Item.Text != "echo: tool echo hi" {
		t.Fatalf("the tool's output %q and the answer %q", first[3].Item.Output, first[4].Item.Text)
	}
	thread := first[0].ThreadID
	if thread == "" {
		t.Fatal("no thread id")
	}
	second := run(append(append([]string{"codex", "exec", "resume", thread}, flags...), "again")...)
	if second[0].ThreadID != thread || second[len(second)-2].Item.Text != "echo: again" {
		t.Fatalf("the resumed turn %+v", second)
	}
	r := record(t, dir)
	if len(r.Runs) != 2 || r.Runs[1].Agent != "codex" || r.Runs[1].Messages[0].Text != "again" || !strings.Contains(strings.Join(r.Runs[1].Args, " "), "resume "+thread) {
		t.Fatalf("record %+v", r)
	}
}
