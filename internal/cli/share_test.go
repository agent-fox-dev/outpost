package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// shareFixture is a NewShared server that records every exchange: A owns
// the tasks, B, C and D are the other members.
type shareFixture struct {
	*servertest.Sessions
}

func newShareFixture(t *testing.T) *shareFixture {
	t.Helper()
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	return &shareFixture{servertest.NewShared(t, servertest.WithRecorder())}
}

// idleTask creates a task of A that ran the prompt and waits until it is
// idle.
func (f *shareFixture) idleTask(t *testing.T, prompt string) int64 {
	t.Helper()
	n := f.CreateTask(t, f.A.Key, prompt)
	f.WaitState(t, n, "idle")
	return n
}

// grant gives the member the role on task n as A.
func (f *shareFixture) grant(t *testing.T, n int64, user, role string) {
	t.Helper()
	if r := f.Do(t, http.MethodPut, taskPath(n, "/grants/"+user), f.A.Key, map[string]any{"role": role}); r.Status != http.StatusOK {
		t.Fatalf("granting %s %s: status %d: %s", user, role, r.Status, r.Body)
	}
}

// heldTask is an idle task A took over.
func (f *shareFixture) heldTask(t *testing.T) int64 {
	t.Helper()
	n := f.idleTask(t, "tool echo x > x.go")
	if r := f.Do(t, http.MethodPost, taskPath(n, "/takeover"), f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("taking task %d over: status %d: %s", n, r.Status, r.Body)
	}
	return n
}

func TestShareCommands(t *testing.T) {
	f := newShareFixture(t)
	s := f.Server
	// task works on with a change to show; shared is B's Driver task.
	task := f.idleTask(t, "tool echo x > a.go")
	f.grant(t, task, f.C.ID, "watcher")
	f.Do(t, http.MethodPost, taskPath(task, "/notes"), f.A.Key, map[string]any{"text": "remember the tests"})
	shared := f.idleTask(t, "say 1")
	f.grant(t, shared, f.B.ID, "driver")

	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"share", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "share", num(task), "--general", "team_watch"}, key: f.A.Key, method: http.MethodPut,
				path: taskPath(task, "/access"), body: `{"general":"team_watch"}`, names: "task " + num(task) + ": general team_watch"}
		}},
		{"grant", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "grant", num(task), "b", "--role", "driver"}, key: f.A.Key, method: http.MethodPut,
				path: taskPath(task, "/grants/b"), body: `{"role":"driver"}`, names: "task " + num(task) + ": b is driver"}
		}},
		{"ungrant", func(t *testing.T) fixture {
			f.grant(t, task, f.D.ID, "watcher")
			return fixture{args: []string{"tasks", "ungrant", num(task), "d"}, key: f.A.Key, method: http.MethodDelete,
				path: taskPath(task, "/grants/d"), names: "task " + num(task) + ": d has no grant", noBody: true}
		}},
		{"note", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "note", num(task), "use the fixtures"}, key: f.A.Key, method: http.MethodPost,
				path: taskPath(task, "/notes"), body: `{"text":"use the fixtures"}`, created: "id"}
		}},
		{"diff", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "diff", num(task)}, key: f.A.Key, method: http.MethodGet,
				path: taskPath(task, "/diff"), names: "+++ b/a.go"}
		}},
		{"comment", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "comment", num(task), "a.go:3", "rename it"}, key: f.A.Key, method: http.MethodPost,
				path: taskPath(task, "/comments"), body: `{"path":"a.go","line":3,"text":"rename it"}`, created: "id"}
		}},
		{"thread", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "thread", num(task)}, key: f.C.Key, method: http.MethodGet,
				path: taskPath(task, "/thread"), names: " a note: remember the tests"}
		}},
		{"stop", func(t *testing.T) fixture {
			n := f.CreateTask(t, f.A.Key, "sleep 60")
			f.WaitState(t, n, "working")
			return fixture{args: []string{"tasks", "stop", num(n)}, key: f.A.Key, method: http.MethodPost,
				path: taskPath(n, "/stop"), names: "task " + num(n) + " stopped"}
		}},
		{"takeover", func(t *testing.T) fixture {
			n := f.idleTask(t, "tool echo y > y.go")
			return fixture{args: []string{"tasks", "takeover", num(n)}, key: f.A.Key, method: http.MethodPost,
				path: taskPath(n, "/takeover"), names: "git push "}
		}},
		{"resume", func(t *testing.T) fixture {
			n := f.heldTask(t)
			return fixture{args: []string{"tasks", "resume", num(n)}, key: f.A.Key, method: http.MethodPost,
				path: taskPath(n, "/resume"), names: "task " + num(n) + " resumed"}
		}},
		{"list --shared", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "list", "--shared"}, key: f.B.Key, method: http.MethodGet,
				path: "/api/v1/tasks", query: "shared=true", names: "  driver\n"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, s, tc.setup) })
	}

	t.Run("the plain thread is one line for each entry", func(t *testing.T) {
		code, stdout, stderr := run(t, s.URL, f.A.Key, "tasks", "thread", num(task))
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if code != 0 || len(lines) < 3 {
			t.Fatalf("exit %d, stdout\n%s\nstderr\n%s", code, stdout, stderr)
		}
		for _, l := range lines {
			if !servertest.MillisUTC.MatchString(strings.Fields(l)[0]) || !strings.Contains(l, " a ") {
				t.Fatalf("the thread line %q is not '<time> <username> <type>: <text>'", l)
			}
		}
		if !strings.HasSuffix(lines[len(lines)-1], " a comment: rename it") {
			t.Fatalf("the thread's last line is %q", lines[len(lines)-1])
		}
	})

	t.Run("the plain lines", func(t *testing.T) {
		n := f.idleTask(t, "tool echo w > w.go")
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"tasks", "note", num(task), "plain"}, `^note [0-9a-f-]{36} waits for the next session\n$`},
			{[]string{"tasks", "comment", num(task), "a.go:1", "plain"}, `^comment [0-9a-f-]{36} sent\n$`},
			{[]string{"tasks", "takeover", num(n)}, `^git push http://127\.0\.0\.1:[0-9]+/\S+ HEAD:outpost/` + num(n) + `\n$`},
		} {
			code, stdout, stderr := run(t, s.URL, f.A.Key, tc.args...)
			if code != 0 || !regexp.MustCompile(tc.want).MatchString(stdout) {
				t.Fatalf("outpost %s: exit %d, stdout %q, want %s\nstderr\n%s", strings.Join(tc.args, " "), code, stdout, tc.want, stderr)
			}
		}
	})

	// takeover --stop stops the turn first; with none running it goes on.
	for _, tc := range []struct {
		name, prompt, state string
		stopStatus          int
	}{{"takeover --stop of a working task", "sleep 60", "working", http.StatusOK},
		{"takeover --stop of an idle task", "tool echo z > z.go", "idle", http.StatusConflict}} {
		t.Run(tc.name, func(t *testing.T) {
			n := f.CreateTask(t, f.A.Key, tc.prompt)
			f.WaitState(t, n, tc.state)
			mark := len(s.Recorder.Exchanges())
			code, stdout, stderr := run(t, s.URL, f.A.Key, "tasks", "takeover", num(n), "--stop", "--json")
			if code != 0 {
				t.Fatalf("exit %d, stdout\n%s\nstderr\n%s", code, stdout, stderr)
			}
			sent := s.Recorder.Exchanges()[mark:]
			if len(sent) != 2 || sent[0].Method != http.MethodPost || sent[0].Path != taskPath(n, "/stop") || sent[0].Status != tc.stopStatus ||
				sent[1].Method != http.MethodPost || sent[1].Path != taskPath(n, "/takeover") {
				for _, ex := range sent {
					t.Logf("%s %s -> %d", ex.Method, ex.Path, ex.Status)
				}
				t.Fatalf("takeover --stop sent %d requests, want POST stop (%d) then POST takeover", len(sent), tc.stopStatus)
			}
			if !jsonEqual([]byte(stdout), sent[1].ResponseBody) {
				t.Fatalf("stdout\n%s\nis not the takeover's answer\n%s", stdout, sent[1].ResponseBody)
			}
		})
	}
}

func TestShareCommands_Errors(t *testing.T) {
	f := newShareFixture(t)
	s := f.Server
	n := f.idleTask(t, "say 1")
	f.grant(t, n, f.B.ID, "driver")

	for _, tc := range []struct {
		name, key string
		args      []string
		message   string
	}{
		{"a Driver granting", f.B.Key, []string{"tasks", "grant", num(n), "c", "--role", "watcher"}, "only the owner can change this"},
		{"resuming a task not held", f.A.Key, []string{"tasks", "resume", num(n)}, "task is not held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, _ := run(t, s.URL, tc.key, tc.args...)
			if code != 1 || !strings.Contains(stdout, tc.message) {
				t.Fatalf("exit %d, stdout\n%s\nwant exit 1 and %q", code, stdout, tc.message)
			}
			code, stdout, _ = run(t, s.URL, tc.key, append(tc.args, "--json")...)
			var env struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if code != 1 || json.Unmarshal(bytes.TrimSpace([]byte(stdout)), &env) != nil || env.Error.Message != tc.message {
				t.Fatalf("with --json: exit %d, stdout\n%s", code, stdout)
			}
		})
	}

	t.Run("a comment with no line", func(t *testing.T) {
		mark := len(s.Recorder.Exchanges())
		stdout, stderr, err := execute(t, s.URL, f.A.Key, "", "tasks", "comment", num(n), "a.go", "text")
		if code := apikit.CLIExitCode(err); code != 2 {
			t.Fatalf("exit %d, want 2 (error %v)\nstdout\n%s\nstderr\n%s", code, err, stdout, stderr)
		}
		if sent := s.Recorder.Exchanges()[mark:]; len(sent) != 0 {
			t.Fatalf("the command sent %d requests, want none", len(sent))
		}
	})
}
