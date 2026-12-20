package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/cli"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// createIn creates mia's task in the workspace with the prompt and answers
// its number.
func (f *taskFixture) createIn(t *testing.T, workspace, prompt string) int64 {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey,
		map[string]any{"workspace": workspace, "agent": "claude-code", "model": "sonnet", "prompt": prompt})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task in %s: status %d: %s", workspace, r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// waitFixture is the task fixture with a GitHub workspace gh, whose hub
// reports CI, and a git workspace svc whose services.yaml declares a
// service on port 8080.
type waitFixture struct {
	*taskFixture
	gh *gitrepo.Repo
}

func newWaitFixture(t *testing.T) *waitFixture {
	t.Helper()
	f := &waitFixture{taskFixture: newTaskFixture(t)}
	f.gh = f.github.AddRepo(t, "acme/gh")
	gh := workspaceBody("gh", "github", "acme/gh")
	gh["hub_url"], gh["credential"] = f.github.URL(), f.github.Token()
	f.mustRegister(t, gh)
	repo := gitrepo.New(t)
	repo.Commit(t, gitrepo.DefaultBranch, map[string]string{
		".agents/services.yaml": "services:\n  - name: web\n    command: sleep 600\n    port: 8080\n  - name: worker\n    command: sleep 600\n",
	}, "Declare the services")
	f.mustRegister(t, workspaceBody("svc", "git", gitrepo.ServeHTTP(t, "127.0.0.1:0", repo).RepoURL()))
	return f
}

// checkWaitCommand runs the command of the fixture with --json, asserting
// the one request it sends and that stdout is the answer's body (nothing
// for a 204), then without, asserting that stdout is the plain text the
// function gives for the plain run's answer. Each run takes a fresh
// fixture.
func checkWaitCommand(t *testing.T, s *servertest.Server, setup func(*testing.T) fixture, plain func(answer any) string) {
	t.Helper()
	fx := setup(t)
	mark := len(s.Recorder.Exchanges())
	code, stdout, stderr := runIn(t, s.URL, fx.key, fx.stdin, append(fx.args, "--json")...)
	if code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	sent := s.Recorder.Exchanges()[mark:]
	if len(sent) != 1 {
		t.Fatalf("the command sent %d requests, want 1", len(sent))
	}
	ex := sent[0]
	if ex.Method != fx.method || ex.Path != fx.path {
		t.Fatalf("request %s %s, want %s %s", ex.Method, ex.Path, fx.method, fx.path)
	}
	switch {
	case fx.body == "" && len(bytes.TrimSpace(ex.RequestBody)) != 0:
		t.Fatalf("request body %s, want none", ex.RequestBody)
	case fx.body != "" && !jsonEqual(ex.RequestBody, []byte(fx.body)):
		t.Fatalf("request body %s, want %s", ex.RequestBody, fx.body)
	}
	if fx.noBody {
		if stdout != "" {
			t.Fatalf("stdout %q, want nothing for a 204", stdout)
		}
	} else if !jsonEqual([]byte(stdout), ex.ResponseBody) {
		t.Fatalf("stdout\n%s\nis not the answer\n%s", stdout, ex.ResponseBody)
	}

	fx = setup(t)
	mark = len(s.Recorder.Exchanges())
	code, stdout, stderr = runIn(t, s.URL, fx.key, fx.stdin, fx.args...)
	if code != 0 {
		t.Fatalf("plain run: exit code %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var answer any
	_ = json.Unmarshal(s.Recorder.Exchanges()[mark].ResponseBody, &answer)
	if want := plain(answer); strings.TrimRight(stdout, "\n") != want {
		t.Fatalf("plain output\n%s\nwant\n%s", stdout, want)
	}
}

// get reads a field of a JSON object as text.
func get(v any, key string) string {
	m, _ := v.(map[string]any)
	switch x := m[key].(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return fmt.Sprint(int64(x))
	default:
		return fmt.Sprint(x)
	}
}

// checkinLine is the plain line of a check-in in an answer.
func checkinLine(c any) string {
	every := "once"
	if e := get(c, "every_minutes"); e != "" {
		every = "every " + e + "m"
	}
	return get(c, "id") + " " + get(c, "next_at") + " " + every + " " + get(c, "note")
}

func TestWaitCommands_CallTheirEndpoints(t *testing.T) {
	f := newWaitFixture(t)
	s := f.s
	idle := f.createTask(t, "hello")
	ci := f.createIn(t, "gh", "hello")
	svc := f.createIn(t, "svc", "hello")
	for _, n := range []int64{idle, ci, svc} {
		f.waitState(t, n, "idle")
	}
	main := f.gh.Head("main")
	now := time.Now().UTC()
	at, until := now.Add(24*time.Hour).Format(time.RFC3339), now.Add(48*time.Hour).Format(time.RFC3339)

	schedule := func(t *testing.T, body map[string]any) map[string]any {
		t.Helper()
		r := s.Do(t, http.MethodPost, taskPath(idle, "/checkins"), f.memberKey, body)
		if r.Status != http.StatusCreated {
			t.Fatalf("scheduling a check-in: status %d: %s", r.Status, r.Body)
		}
		var c map[string]any
		r.JSON(t, &c)
		return c
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
		plain func(answer any) string
	}{
		{"set", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "set", num(idle), "--idle-timeout", "10"}, key: f.memberKey,
				method: http.MethodPatch, path: taskPath(idle, ""), body: `{"idle_timeout_m":10}`}
		}, func(any) string { return "idle timeout 10 minutes" }},
		{"checkins", func(t *testing.T) fixture {
			_, _ = s.DB().SqlDB.Exec(`DELETE FROM outpost_checkins`)
			schedule(t, map[string]any{"in_minutes": 60, "note": "look"})
			schedule(t, map[string]any{"in_minutes": 90, "every_minutes": 15, "note": "again"})
			return fixture{args: []string{"tasks", "checkins", num(idle)}, key: f.memberKey,
				method: http.MethodGet, path: taskPath(idle, "/checkins")}
		}, func(answer any) string {
			list, _ := answer.([]any)
			if m, ok := answer.(map[string]any); ok {
				list, _ = m["checkins"].([]any)
			}
			var lines []string
			for _, c := range list {
				lines = append(lines, checkinLine(c))
			}
			return strings.Join(lines, "\n")
		}},
		{"checkin in", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "checkin", num(idle), "--in", "30", "--note", "look"}, key: f.memberKey,
				method: http.MethodPost, path: taskPath(idle, "/checkins"), body: `{"in_minutes":30,"note":"look"}`}
		}, func(answer any) string { return get(answer, "id") + " " + get(answer, "next_at") }},
		{"checkin at", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "checkin", num(idle), "--at", at, "--every", "15", "--until", until, "--note", "n"},
				key: f.memberKey, method: http.MethodPost, path: taskPath(idle, "/checkins"),
				body: fmt.Sprintf(`{"at":%q,"every_minutes":15,"until":%q,"note":"n"}`, at, until)}
		}, func(answer any) string { return get(answer, "id") + " " + get(answer, "next_at") }},
		{"uncheckin", func(t *testing.T) fixture {
			id := get(schedule(t, map[string]any{"in_minutes": 60, "note": "gone"}), "id")
			return fixture{args: []string{"tasks", "uncheckin", num(idle), id}, key: f.memberKey,
				method: http.MethodDelete, path: taskPath(idle, "/checkins/"+id), noBody: true, names: id}
		}, nil},
		{"wait-ci", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "wait-ci", num(ci), "main"}, key: f.memberKey,
				method: http.MethodPost, path: taskPath(ci, "/ci-waits"), body: `{"ref":"main"}`}
		}, func(answer any) string { return get(answer, "id") + " waiting for main at " + main[:7] }},
		{"services", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "services", num(svc)}, key: f.memberKey,
				method: http.MethodGet, path: taskPath(svc, "/services")}
		}, func(any) string { return "web 8080 running\nworker - running" }},
		{"preview", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "preview", num(svc), "8080"}, key: f.memberKey,
				method: http.MethodPost, path: taskPath(svc, "/previews"), body: `{"port":8080}`}
		}, func(answer any) string { return s.URL + get(answer, "url") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plain := tc.plain
			if plain == nil {
				// The uncheckin's plain line names the id of its own run.
				var id string
				setup := tc.setup
				tc.setup = func(t *testing.T) fixture {
					fx := setup(t)
					id = fx.names
					return fx
				}
				plain = func(any) string { return "cancelled " + id }
			}
			checkWaitCommand(t, s, tc.setup, plain)
		})
	}
}

func TestWaitCommands_Errors(t *testing.T) {
	f := newWaitFixture(t)
	n := f.createTask(t, "hello")
	f.waitState(t, n, "idle")
	cases := []struct {
		name    string
		args    []string
		status  int
		message string
	}{
		{"a check-in too far ahead", []string{"tasks", "checkin", num(n), "--in", "20000", "--note", "x"}, http.StatusBadRequest,
			"a check-in can be at most 7 days ahead"},
		{"waiting for CI on plain Git", []string{"tasks", "wait-ci", num(n), "main"}, http.StatusConflict,
			"capability ci unavailable: plain Git reports no CI"},
		{"an idle timeout of 7", []string{"tasks", "set", num(n), "--idle-timeout", "7"}, http.StatusBadRequest,
			"idle_timeout_m must be 5, 10, 15 or 30"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, _ := run(t, f.s.URL, f.memberKey, tc.args...)
			if code != 1 || !strings.Contains(stdout, tc.message) {
				t.Fatalf("exit code %d, stdout\n%s\nwant 1 and %q", code, stdout, tc.message)
			}
			code, stdout, _ = run(t, f.s.URL, f.memberKey, append(tc.args, "--json")...)
			var env struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if code != 1 || json.Unmarshal([]byte(stdout), &env) != nil || env.Error.Code != tc.status || env.Error.Message != tc.message {
				t.Fatalf("with --json: exit %d, stdout\n%s\nwant exit 1 and {error: {code: %d, message: %q}}", code, stdout, tc.status, tc.message)
			}
		})
	}
}

// fakeTerminal is a server answering POST /api/v1/tasks/3/terminal and
// the WebSocket of its ticket, as a shell would: an input holding "echo
// hi" is answered "hi", one holding "exit" closes the socket.
type fakeTerminal struct {
	srv *httptest.Server

	mu     sync.Mutex
	posts  int
	opened int
	frames []string // text frames, and "input:<text>" for binary ones
}

func newFakeTerminal(t *testing.T) *fakeTerminal {
	ft := &fakeTerminal{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/tasks/3/terminal", func(w http.ResponseWriter, _ *http.Request) {
		ft.mu.Lock()
		ft.posts++
		ft.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"url":"/t/the-ticket","expires_at":"2026-12-20T10:05:00.000Z"}`)
	})
	mux.HandleFunc("GET /t/the-ticket", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ft.mu.Lock()
		ft.opened++
		ft.mu.Unlock()
		ctx := r.Context()
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			ft.mu.Lock()
			if typ == websocket.MessageText {
				ft.frames = append(ft.frames, string(data))
			} else {
				ft.frames = append(ft.frames, "input:"+string(data))
			}
			ft.mu.Unlock()
			if typ != websocket.MessageBinary {
				continue
			}
			if strings.Contains(string(data), "echo hi") {
				_ = conn.Write(ctx, websocket.MessageBinary, []byte("hi\r\n"))
			}
			if strings.Contains(string(data), "exit") {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	})
	ft.srv = httptest.NewServer(mux)
	t.Cleanup(ft.srv.Close)
	return ft
}

func (ft *fakeTerminal) seen() (posts, opened int, frames []string) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.posts, ft.opened, append([]string(nil), ft.frames...)
}

// waitFrame waits until a frame satisfies ok, failing the test after 10 s.
func (ft *fakeTerminal) waitFrame(t *testing.T, what string, ok func(frames []string) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, frames := ft.seen(); ok(frames) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, _, frames := ft.seen()
	t.Fatalf("no %s among the frames %q", what, frames)
}

// resizeOf answers the size a resize frame gives, ok false for any other
// frame.
func resizeOf(frame string) (cols, rows int, ok bool) {
	var f struct {
		Resize *struct {
			Cols int `json:"cols"`
			Rows int `json:"rows"`
		} `json:"resize"`
	}
	if json.Unmarshal([]byte(frame), &f) != nil || f.Resize == nil {
		return 0, 0, false
	}
	return f.Resize.Cols, f.Resize.Rows, true
}

func TestTerminalCommand(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	ft := newFakeTerminal(t)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ptmx.Close(); tty.Close() })
	if err := pty.Setsize(ptmx, &pty.Winsize{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	var outMu sync.Mutex
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			outMu.Lock()
			output.Write(buf[:n])
			outMu.Unlock()
			if err != nil {
				return
			}
		}
	}()

	root := cli.NewRootCommand()
	root.SetIn(tty)
	root.SetOut(tty)
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetArgs([]string{"--endpoint-url", ft.srv.URL, "--api-key", "ak_00000000_0000", "tasks", "terminal", "3"})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(context.Background()) }()

	ft.waitFrame(t, "first frame", func(frames []string) bool { return len(frames) > 0 })
	if _, _, frames := ft.seen(); !func() bool { c, r, ok := resizeOf(frames[0]); return ok && c == 80 && r == 24 }() {
		t.Fatalf("the first frame is %q, want a resize to 80x24", frames[0])
	}
	if err := pty.Setsize(ptmx, &pty.Winsize{Cols: 100, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	ft.waitFrame(t, "resize to 100x30", func(frames []string) bool {
		for _, f := range frames[1:] {
			if c, r, ok := resizeOf(f); ok && c == 100 && r == 30 {
				return true
			}
		}
		return false
	})
	if _, err := ptmx.Write([]byte("echo hi; exit\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if code := apikit.CLIExitCode(err); code != 0 {
			t.Fatalf("exit code %d (%v)\nstderr:\n%s", code, err, stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the command did not end after the shell exited")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		outMu.Lock()
		got := output.String()
		outMu.Unlock()
		if strings.Contains(got, "hi") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the output %q does not hold hi", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if posts, opened, _ := ft.seen(); posts != 1 || opened != 1 {
		t.Fatalf("%d POSTs of the terminal and %d WebSockets opened, want 1 and 1", posts, opened)
	}
}

func TestTerminalCommand_SocketRefused(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/tasks/3/terminal", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"url":"/t/the-ticket","expires_at":"2026-12-20T10:05:00.000Z"}`)
	})
	mux.HandleFunc("GET /t/the-ticket", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, `{"error":{"code":502,"message":"terminal unavailable: task 3 is queued after 1m0s"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ptmx.Close(); tty.Close() })

	root := cli.NewRootCommand()
	root.SetIn(tty)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"--endpoint-url", srv.URL, "--api-key", "ak_00000000_0000", "tasks", "terminal", "3"})
	err = root.ExecuteContext(context.Background())
	if code := apikit.CLIExitCode(err); code != 1 {
		t.Fatalf("exit code %d (%v), want 1", code, err)
	}
	if out := stdout.String() + stderr.String(); !strings.Contains(out, "terminal unavailable: task 3 is queued after 1m0s") {
		t.Fatalf("the output %q does not hold the API's message", out)
	}
}
