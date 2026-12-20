package guard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/cli"
	"github.com/agent-fox-dev/outpost/internal/guard"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// hookAnswer is the guard's answer to the agent's hook.
type hookAnswer struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// runGuard runs `outpost guard` in this process with stdin, and answers
// its error and standard output.
func runGuard(stdin string) (error, string) {
	root := cli.NewRootCommand()
	var out, errOut bytes.Buffer
	root.SetArgs([]string{"guard"})
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&errOut)
	err := root.ExecuteContext(context.Background())
	return err, out.String()
}

// decision parses one hook answer line.
func decision(t *testing.T, out string) (string, string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var a hookAnswer
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &a) != nil || a.HookSpecificOutput.HookEventName != "PreToolUse" {
		t.Fatalf("the guard printed %q, want one hook answer line", out)
	}
	return a.HookSpecificOutput.PermissionDecision, a.HookSpecificOutput.PermissionDecisionReason
}

func hookInput(command string) string {
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_input": map[string]any{"command": command}, "cwd": "/outpost/repo"})
	return string(b)
}

// TestGuardCommand runs the guard in this process, its environment set
// with t.Setenv, so it does not run in parallel.
func TestGuardCommand(t *testing.T) {
	g := newGuardedWith(t, []servertest.Option{servertest.WithRecorder()})
	n, tok := g.task(t, nil)
	// The held pushes stay undecided until the test decides: their
	// reviewer never answers.
	g.setReviewer(t, n, "hang")
	writeToken := guardEnv(t, g, n)
	writeToken(tok)
	guardPath := "/api/v1/tasks/" + itoa(n) + "/guard"
	exchanges := func(method, prefix string) []servertest.Exchange {
		var out []servertest.Exchange
		for _, e := range g.Recorder.Exchanges() {
			if e.Method == method && strings.HasPrefix(e.Path, prefix) {
				out = append(out, e)
			}
		}
		return out
	}

	// A safe call is allowed after one POST.
	err, out := runGuard(hookInput("ls"))
	if d, _ := decision(t, out); err != nil || d != "allow" || len(exchanges(http.MethodPost, guardPath)) != 1 {
		t.Fatalf("ls: %v %q, %d POSTs", err, out, len(exchanges(http.MethodPost, guardPath)))
	}

	// held runs the guard on a push and answers the action's id once it
	// has polled polls times, then the guard's output.
	held := func(polls int, meanwhile func(id string)) string {
		t.Helper()
		before := len(exchanges(http.MethodGet, guardPath+"/"))
		done := make(chan string, 1)
		go func() { _, out := runGuard(hookInput("git push origin main")); done <- out }()
		eventually(t, "the polls", func() bool { return len(exchanges(http.MethodGet, guardPath+"/"))-before >= polls })
		gets := exchanges(http.MethodGet, guardPath+"/")
		meanwhile(strings.TrimPrefix(gets[len(gets)-1].Path, guardPath+"/"))
		select {
		case out := <-done:
			return out
		case <-time.After(10 * time.Second):
			t.Fatal("the guard did not answer")
			return ""
		}
	}
	out = held(3, func(id string) {
		if err := guard.Decide(context.Background(), g.DB().SqlDB, id, false, "a", "refused by a"); err != nil {
			t.Fatal(err)
		}
	})
	if d, reason := decision(t, out); d != "deny" || reason != "refused by a" {
		t.Fatalf("a refused push: %s %q", d, reason)
	}
	for _, e := range exchanges(http.MethodGet, guardPath+"/") {
		if e.Query != "wait=0.2" {
			t.Fatalf("a poll asked %q, want wait=0.2", e.Query)
		}
	}

	// The token is read again for each poll; one that no longer holds
	// ends the session.
	out = held(1, func(string) { writeToken("not-a-token") })
	if d, reason := decision(t, out); d != "deny" || reason != "the session ended" {
		t.Fatalf("a poll answered 401: %s %q", d, reason)
	}
	writeToken(tok)

	// Another 4xx denies with the API's message.
	out = held(1, func(id string) {
		if _, err := g.DB().SqlDB.Exec(`DELETE FROM outpost_guard_actions WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	})
	if d, reason := decision(t, out); d != "deny" || reason != "guarded action not found" {
		t.Fatalf("a poll answered 404: %s %q", d, reason)
	}

	// A server that cannot be reached is retried for the retry window.
	t.Setenv("OUTPOST_SESSION_URL", servertest.ClosedPortURL(t))
	start := time.Now()
	err, out = runGuard(hookInput("ls"))
	took := time.Since(start)
	d, reason := decision(t, out)
	if err != nil || d != "deny" || !strings.HasPrefix(reason, "Outpost could not be reached: ") {
		t.Fatalf("an unreachable server: %v %s %q", err, d, reason)
	}
	if took < time.Second || took > 4*time.Second {
		t.Fatalf("the guard gave up after %v, want the 1 s retry window", took)
	}

	settingsReachTheSession(t, g, n)
}

// guardEnv gives the guard command, run in this process, task n's
// settings and a home of its own; writeToken writes the session token it
// reads there.
func guardEnv(t *testing.T, g *guarded, n int64) (writeToken func(string)) {
	t.Helper()
	home := t.TempDir()
	tokenFile := filepath.Join(home, ".outpost", "token")
	t.Setenv("HOME", home)
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	t.Setenv("OUTPOST_SESSION_URL", g.URL)
	t.Setenv("OUTPOST_TASK", itoa(n))
	t.Setenv("OUTPOST_GUARD_RETRY_WINDOW", "1s")
	t.Setenv("OUTPOST_GUARD_RETRY_EVERY", "100ms")
	t.Setenv("OUTPOST_GUARD_POLL_WAIT", "200ms")
	return func(s string) {
		if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tokenFile, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// settingsReachTheSession asserts that the server's guard settings are in
// task n's agent environment and its session.env.
func settingsReachTheSession(t *testing.T, g *guarded, n int64) {
	t.Helper()
	var claude map[string]string
	for _, e := range g.Local.Execs() {
		if len(e.Cmd) > 0 && e.Cmd[0] == "claude" && flag(e.Cmd, "--input-format") == "stream-json" {
			claude = e.Env
		}
	}
	env, err := os.ReadFile(filepath.Join(g.Local.VolumeDir("outpost-task-"+itoa(n)), "home", ".outpost", "session.env"))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"OUTPOST_GUARD_RETRY_WINDOW": "1s", "OUTPOST_GUARD_RETRY_EVERY": "100ms", "OUTPOST_GUARD_POLL_WAIT": "200ms"} {
		if claude[k] != v || !strings.Contains(string(env), k+"="+v+"\n") {
			t.Fatalf("%s: the agent has %q, session.env:\n%s", k, claude[k], env)
		}
	}
}
