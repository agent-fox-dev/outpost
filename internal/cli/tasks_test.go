package cli_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
)

// taskFixture is the workspace fixture with the fake agent as claude and
// codex on the local engine's PATH, and the member mia holding a
// claude-code API key account.
type taskFixture struct {
	*workspaceFixture
}

func newTaskFixture(t *testing.T) *taskFixture {
	t.Helper()
	f := &taskFixture{newWorkspaceFixture(t)}
	f.s.LocalEngine().PathDirs(agenttest.Install(t))
	f.s.ConnectAccount(t, f.memberKey, "claude-code", "api_key", "mine")
	return f
}

// createTask creates mia's task in the workspace web with the prompt and
// answers its number.
func (f *taskFixture) createTask(t *testing.T, prompt string) int64 {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey,
		map[string]any{"workspace": "web", "agent": "claude-code", "model": "sonnet", "prompt": prompt})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: status %d: %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// waitState waits until task n is in the state, failing the test after
// 20 s or when the task fails instead.
func (f *taskFixture) waitState(t *testing.T, n int64, state string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		err := f.s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_tasks WHERE number = ?`, n).Scan(&last)
		if err == nil && last == state {
			return
		}
		if err == nil && last == "failed" && state != "failed" {
			t.Fatalf("task %d failed, want %s", n, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %d is %q after 20 s, want %q", n, last, state)
}

// nextNumber is the number the next task created will take.
func (f *taskFixture) nextNumber(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.s.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_tasks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// num is a task number as the command line and the paths give it.
func num(n int64) string { return strconv.FormatInt(n, 10) }

// taskPath is the API path of task n, followed by rest.
func taskPath(n int64, rest string) string { return "/api/v1/tasks/" + num(n) + rest }

func TestTaskCommands_CallTheirEndpoints(t *testing.T) {
	f := newTaskFixture(t)
	s, eng := f.s, f.s.LocalEngine()

	// ready is idle after its first turn; talker's first turn wrote more
	// than fifteen events; busy works for a minute on its first turn.
	ready := f.createTask(t, "hello")
	talker := f.createTask(t, "say 20")
	busy := f.createTask(t, "sleep 60")
	f.waitState(t, ready, "idle")
	f.waitState(t, talker, "idle")

	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"create", func(t *testing.T) fixture {
			return fixture{args: []string{"tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet", "--prompt", "hi"},
				key: f.memberKey, method: http.MethodPost, path: "/api/v1/tasks",
				body: `{"workspace":"web","agent":"claude-code","model":"sonnet","prompt":"hi"}`, names: "outpost/" + num(f.nextNumber(t))}
		}},
		{"create with the prompt on stdin", func(t *testing.T) fixture {
			return fixture{args: []string{"tasks", "create", "--workspace", "web", "--base", "main", "--agent", "claude-code", "--model", "sonnet",
				"--title", "Say hi"}, key: f.memberKey, stdin: "hi\n", method: http.MethodPost, path: "/api/v1/tasks",
				body:  `{"workspace":"web","base_branch":"main","agent":"claude-code","model":"sonnet","title":"Say hi","prompt":"hi"}`,
				names: "outpost/" + num(f.nextNumber(t))}
		}},
		{"list", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "list"}, key: f.memberKey, method: http.MethodGet, path: "/api/v1/tasks", names: "outpost/" + num(talker)}
		}},
		{"show", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "show", num(ready)}, key: f.memberKey, method: http.MethodGet, path: taskPath(ready, ""),
				names: "outpost/" + num(ready)}
		}},
		{"send", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "send", num(ready), "next"}, key: f.memberKey, method: http.MethodPost,
				path: taskPath(ready, "/messages"), body: `{"text":"next"}`, names: "task " + num(ready)}
		}},
		{"send steered", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "send", num(ready), "--steer", "now"}, key: f.memberKey, method: http.MethodPost,
				path: taskPath(ready, "/messages"), body: `{"text":"now","mode":"steer"}`, names: "task " + num(ready)}
		}},
		{"withdraw", func(t *testing.T) fixture {
			r := s.Do(t, http.MethodPost, taskPath(busy, "/messages"), f.memberKey, map[string]any{"text": "later"})
			var m struct{ ID, State string }
			r.JSON(t, &m)
			if r.Status != http.StatusCreated || m.State != "queued" {
				t.Fatalf("queueing a message: status %d: %s", r.Status, r.Body)
			}
			return fixture{args: []string{"tasks", "withdraw", num(busy), m.ID}, key: f.memberKey, method: http.MethodDelete,
				path: taskPath(busy, "/messages/"+m.ID), names: m.ID, noBody: true}
		}},
		{"retry", func(t *testing.T) fixture {
			eng.FailStart("the engine cannot start containers")
			n := f.createTask(t, "again")
			f.waitState(t, n, "failed")
			eng.Clear()
			return fixture{args: []string{"tasks", "retry", num(n)}, key: f.memberKey, method: http.MethodPost,
				path: taskPath(n, "/retry"), names: "task " + num(n), noBody: true}
		}},
		{"setup", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "setup", num(ready)}, key: f.memberKey, method: http.MethodPost,
				path: taskPath(ready, "/setup"), names: "task " + num(ready), noBody: true}
		}},
		{"archive", func(t *testing.T) fixture {
			n := f.createTask(t, "bye")
			return fixture{args: []string{"tasks", "archive", num(n)}, key: f.memberKey, method: http.MethodPost,
				path: taskPath(n, "/archive"), names: "outpost/" + num(n)}
		}},
		{"transcript", func(t *testing.T) fixture {
			r := s.Do(t, http.MethodGet, taskPath(talker, "/transcript?after=10&limit=5"), f.memberKey, nil)
			var page struct {
				Events []struct {
					Data map[string]any `json:"data"`
				} `json:"events"`
			}
			r.JSON(t, &page)
			if r.Status != http.StatusOK || len(page.Events) == 0 {
				t.Fatalf("reading the transcript: status %d: %s", r.Status, r.Body)
			}
			text, _ := page.Events[0].Data["text"].(string)
			return fixture{args: []string{"tasks", "transcript", num(talker), "--after", "10", "--limit", "5"}, key: f.memberKey,
				method: http.MethodGet, path: taskPath(talker, "/transcript"), query: "after=10&limit=5", names: text}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, s, tc.setup) })
	}
}

func TestTaskCommands_ReportAPIErrors(t *testing.T) {
	f := newTaskFixture(t)
	_, otherKey := f.s.MakeMember(t, "otto")
	n := f.createTask(t, "hello")
	archived := f.createTask(t, "bye")
	if r := f.s.Do(t, http.MethodPost, taskPath(archived, "/archive"), f.memberKey, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving task %d: status %d: %s", archived, r.Status, r.Body)
	}

	cases := []struct {
		name    string
		key     string
		args    []string
		status  int
		message string
	}{
		{"creating a task for an agent with no account", f.memberKey,
			[]string{"tasks", "create", "--workspace", "web", "--agent", "codex", "--model", "gpt-5", "--prompt", "hi"},
			http.StatusConflict, "connect an account for codex"},
		{"sending to an archived task", f.memberKey, []string{"tasks", "send", num(archived), "x"}, http.StatusConflict, "task is archived"},
		{"showing another member's task", otherKey, []string{"tasks", "show", num(n)}, http.StatusNotFound, "task not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, _ := run(t, f.s.URL, tc.key, tc.args...)
			if code != 1 {
				t.Fatalf("exit code %d, want 1\nstdout:\n%s", code, stdout)
			}
			if !strings.Contains(stdout, tc.message) {
				t.Fatalf("stdout does not carry %q:\n%s", tc.message, stdout)
			}
			code, stdout, _ = run(t, f.s.URL, tc.key, append(tc.args, "--json")...)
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
