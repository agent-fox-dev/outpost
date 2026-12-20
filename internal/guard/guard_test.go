package guard_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// guarded is a server whose claude-code sessions run the real guard, with
// short timeouts, a workspace allowing h.example, and the members A and
// B.
type guarded struct {
	*servertest.Sessions
	clock *servertest.Clock
	// opts build the server again on its directories (restart).
	opts []servertest.Option
}

// reviewerModel is the workspace's reviewer model.
const reviewerModel = "claude-haiku-4-5"

// SessionURL is the URL the test's sessions reach the server at.
func (g *guarded) SessionURL() string { return g.URL }

func newGuarded(t *testing.T, opts ...func(*server.Options)) *guarded {
	t.Helper()
	return newGuardedWith(t, nil, opts...)
}

func newGuardedWith(t *testing.T, extra []servertest.Option, opts ...func(*server.Options)) *guarded {
	t.Helper()
	clk := servertest.NewClock()
	binary := servertest.OutpostBinary(t)
	s := servertest.NewSessions(t, append([]servertest.Option{servertest.WithClock(clk), servertest.WithOptions(func(o *server.Options) {
		o.GuardBinary = binary
		o.ReviewTimeout, o.GuardRetryWindow = time.Second, time.Second
		o.GuardRetryEvery, o.GuardPollWait = 100*time.Millisecond, 200*time.Millisecond
		o.EgressAddr = "127.0.0.1:0"
		for _, fn := range opts {
			fn(o)
		}
	})}, extra...)...)
	// The sessions, run on the host by enginetest.Local, reach the server
	// at its own address.
	s.Tasks().SetSessionURL(func() string { return s.URL })
	g := &guarded{Sessions: s, clock: clk, opts: append([]servertest.Option{servertest.WithClock(clk), servertest.WithEngine(s.Local),
		servertest.WithOptions(func(o *server.Options) {
			o.GuardBinary = binary
			o.ReviewTimeout, o.GuardRetryWindow = time.Second, time.Second
			o.GuardRetryEvery, o.GuardPollWait = 100*time.Millisecond, 200*time.Millisecond
			o.EgressAddr = "127.0.0.1:0"
			for _, fn := range opts {
				fn(o)
			}
		})}, extra...)}
	if r := s.Do(t, http.MethodPatch, "/api/v1/workspaces/"+s.Workspace, s.Admin.Key, map[string]any{
		"allowed_hosts": []string{"h.example"},
		"models":        map[string]any{"reviewer": map[string]any{"model": reviewerModel, "provider": "anthropic"}},
	}); r.Status != http.StatusOK {
		t.Fatalf("allowing h.example and setting the reviewer: status %d %s", r.Status, r.Body)
	}
	return g
}

// task creates a task of A with the fields over the defaults and answers
// its number and session token once its first turn ended.
func (g *guarded) task(t *testing.T, fields map[string]any) (int64, string) {
	t.Helper()
	r := g.create(t, fields)
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: status %d %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number, g.token(t, v.Number)
}

// token waits for task n's session token, its volume created meanwhile.
func (g *guarded) token(t *testing.T, n int64) string {
	t.Helper()
	var tok string
	eventually(t, "the session token", func() bool {
		dir := g.Local.VolumeDir(tasks.ContainerName(n))
		if dir == "" {
			return false
		}
		b, _ := os.ReadFile(filepath.Join(dir, "home", ".outpost", "token"))
		tok = strings.TrimSpace(string(b))
		return tok != ""
	})
	return tok
}

// ask posts a tool call to task n's guard with tok.
func (g *guarded) ask(t *testing.T, n int64, tok, tool string, input map[string]any) *servertest.Response {
	t.Helper()
	return g.Do(t, http.MethodPost, "/api/v1/tasks/"+itoa(n)+"/guard", tok, map[string]any{
		"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": input, "cwd": "/outpost/repo",
	})
}

// guardEvents are task n's guard transcript events.
func (g *guarded) guardEvents(t *testing.T, n int64) []map[string]any {
	t.Helper()
	rows, err := g.DB().SqlDB.Query(`SELECT e.data FROM outpost_transcript e JOIN outpost_tasks t ON t.id = e.task_id
		WHERE t.number = ? AND e.kind = 'guard' ORDER BY e.seq`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(raw), &m)
		out = append(out, m)
	}
	return out
}

// verdict is a guard route's answer.
type verdict struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

func TestGuard_AllowsAtOnce(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	full, fullTok := g.task(t, map[string]any{"mode": "full"})
	auto, autoTok := g.task(t, nil)
	switched, switchedTok := g.task(t, map[string]any{"mode": "full", "prompt": "sleep 3"})
	g.WaitState(t, switched, "working")
	if r := g.Do(t, http.MethodPatch, "/api/v1/tasks/"+itoa(switched), g.A.Key, map[string]any{"mode": "auto"}); r.Status != http.StatusOK {
		t.Fatalf("switching to auto during the turn: status %d", r.Status)
	}
	for _, tc := range []struct {
		name  string
		n     int64
		tok   string
		tool  string
		input map[string]any
		setup func()
		want  verdict
	}{
		{"full mode", full, fullTok, "Bash", map[string]any{"command": "git push origin main"}, nil, verdict{Kind: "push", State: "allowed", By: "mode"}},
		{"the turn's mode", switched, switchedTok, "Bash", map[string]any{"command": "git push origin main"}, nil, verdict{Kind: "push", State: "allowed", By: "mode"}},
		{"an allowed host", auto, autoTok, "Bash", map[string]any{"command": "curl https://pypi.org/x"}, func() {
			if r := g.Do(t, http.MethodPatch, "/api/v1/workspaces/"+g.Workspace, g.Admin.Key, map[string]any{"allowed_hosts": []string{"pypi.org"}}); r.Status != http.StatusOK {
				t.Fatalf("allowing pypi.org: status %d", r.Status)
			}
		}, verdict{Kind: "none", State: "allowed", By: "rules"}},
		{"a safe command", auto, autoTok, "Bash", map[string]any{"command": "go test ./..."}, nil, verdict{Kind: "none", State: "allowed", By: "rules"}},
		{"a write in the repository", auto, autoTok, "Write", map[string]any{"file_path": "/outpost/repo/a.go", "content": "x"}, nil, verdict{Kind: "none", State: "allowed", By: "rules"}},
	} {
		if tc.setup != nil {
			tc.setup()
		}
		start := time.Now()
		r := g.ask(t, tc.n, tc.tok, tc.tool, tc.input)
		took := time.Since(start)
		var v verdict
		r.JSON(t, &v)
		if r.Status != http.StatusCreated || v.ID == "" || v.Kind != tc.want.Kind || v.State != tc.want.State || v.By != tc.want.By {
			t.Fatalf("%s: status %d %s", tc.name, r.Status, r.Body)
		}
		if took > 100*time.Millisecond {
			t.Errorf("%s: answered after %v", tc.name, took)
		}
	}
	for _, n := range []int64{full, auto, switched} {
		if evs := g.guardEvents(t, n); len(evs) != 0 {
			t.Fatalf("task %d has guard events %v", n, evs)
		}
	}
	var requests int
	_ = g.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_asks`).Scan(&requests)
	if requests != 0 {
		t.Fatalf("%d requests were made", requests)
	}
}

func TestGuard_Rejects(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	one, tok := g.task(t, nil)
	two, _ := g.task(t, nil)
	// The held push stays undecided: its reviewer never answers.
	g.setReviewer(t, one, "hang")
	if r := g.ask(t, one, g.A.Key, "Bash", map[string]any{"command": "ls"}); r.Status != http.StatusForbidden || r.ErrorMessage() != "only a session may ask the guard" {
		t.Fatalf("with an API key: status %d %q", r.Status, r.ErrorMessage())
	}
	if r := g.ask(t, two, tok, "Bash", map[string]any{"command": "ls"}); r.Status != http.StatusForbidden || r.ErrorMessage() != "this token is limited to task "+itoa(one) {
		t.Fatalf("on another task: status %d %q", r.Status, r.ErrorMessage())
	}
	if r := g.Do(t, http.MethodPost, "/api/v1/tasks/"+itoa(one)+"/guard", tok, map[string]any{"tool_input": map[string]any{}}); r.Status != http.StatusBadRequest || r.ErrorMessage() != "tool_name is required" {
		t.Fatalf("without tool_name: status %d %q", r.Status, r.ErrorMessage())
	}
	base := "/api/v1/tasks/" + itoa(one) + "/guard/"
	if r := g.Do(t, http.MethodGet, base+"unknown", tok, nil); r.Status != http.StatusNotFound || r.ErrorMessage() != "guarded action not found" {
		t.Fatalf("an unknown action: status %d %q", r.Status, r.ErrorMessage())
	}
	var held verdict
	r := g.ask(t, one, tok, "Bash", map[string]any{"command": "git push origin main"})
	r.JSON(t, &held)
	if r.Status != http.StatusCreated || held.State != "held" || held.Kind != "push" {
		t.Fatalf("a push: status %d %s", r.Status, r.Body)
	}
	for _, w := range []string{"61", "-1", "x"} {
		if r := g.Do(t, http.MethodGet, base+held.ID+"?wait="+w, tok, nil); r.Status != http.StatusBadRequest || r.ErrorMessage() != "wait must be 0 to 60" {
			t.Fatalf("wait %s: status %d %q", w, r.Status, r.ErrorMessage())
		}
	}
	for _, w := range []string{"0", "0.2"} {
		start := time.Now()
		r := g.Do(t, http.MethodGet, base+held.ID+"?wait="+w, tok, nil)
		took := time.Since(start)
		if r.Status != http.StatusOK {
			t.Fatalf("wait %s: status %d %s", w, r.Status, r.Body)
		}
		if w == "0.2" && (took < 200*time.Millisecond || took > time.Second) {
			t.Fatalf("wait 0.2 on an undecided action answered after %v", took)
		}
	}
	done := make(chan *servertest.Response, 1)
	go func() { done <- g.Do(t, http.MethodGet, base+held.ID+"?wait=60", tok, nil) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := g.DB().SqlDB.Exec(`UPDATE outpost_guard_actions SET state = 'refused', by = 'a', reason = 'no' WHERE id = ?`, held.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		var v verdict
		r.JSON(t, &v)
		if r.Status != http.StatusOK || v.State != "refused" {
			t.Fatalf("wait 60 after the decision: status %d %s", r.Status, r.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait 60 did not answer once the action was decided")
	}
}

func TestGuard_FailsClosed(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	n, _ := g.task(t, nil)
	g.WaitState(t, n, "idle")
	// The guard cannot run: its binary is one the container cannot execute.
	vol := g.Local.VolumeDir(tasks.ContainerName(n))
	if err := os.WriteFile(filepath.Join(vol, "home", ".outpost", "bin", "outpost"), []byte("#!/bin/sh\nexit 126\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.send(t, n, "tool Bash "+toJSON(map[string]string{"command": "touch ran"}))
	g.WaitState(t, n, "idle")
	if _, err := os.Stat(filepath.Join(vol, "repo", "ran")); err == nil {
		t.Fatal("the call ran without its guard")
	}
	if results := g.toolResults(t, n); len(results) == 0 || results[len(results)-1] != "outpost: the guard could not run" {
		t.Fatalf("the call's result %q, want \"outpost: the guard could not run\"", results)
	}
}
