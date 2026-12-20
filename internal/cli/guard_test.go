package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestModeCommands(t *testing.T) {
	f := newTaskFixture(t)
	n := f.createTask(t, "hello")
	f.waitState(t, n, "idle")
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"tasks set --mode", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "set", num(n), "--mode", "full"}, key: f.memberKey, method: http.MethodPatch,
				path: taskPath(n, ""), body: `{"mode":"full"}`, names: "task " + num(n) + ": mode full"}
		}},
		{"tasks create --mode", func(t *testing.T) fixture {
			return fixture{args: []string{"tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet", "--prompt", "hi",
				"--mode", "full"}, key: f.memberKey, method: http.MethodPost, path: "/api/v1/tasks",
				body:  `{"workspace":"web","agent":"claude-code","model":"sonnet","prompt":"hi","mode":"full"}`,
				names: "outpost/" + num(f.nextNumber(t))}
		}},
		{"workspaces set --allowed-hosts", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "set", "docs", "--allowed-hosts", "pypi.org,*.corp.example"}, key: f.adminKey,
				method: http.MethodPatch, path: "/api/v1/workspaces/docs", body: `{"allowed_hosts":["pypi.org","*.corp.example"]}`,
				names: "workspace docs: allowed hosts pypi.org, *.corp.example"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, f.s, tc.setup) })
	}
}

// errorServer answers every request with the API's error envelope and
// records what it was sent.
type errorServer struct {
	*httptest.Server
	mu   sync.Mutex
	sent []string // "METHOD path body"
}

func newErrorServer(t *testing.T, status int, message string) *errorServer {
	t.Helper()
	s := &errorServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.sent = append(s.sent, r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(body)))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": message}})
	}))
	t.Cleanup(s.Close)
	return s
}

func TestModeCommands_Errors(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	for _, tc := range []struct {
		name    string
		args    []string
		status  int
		message string
		sent    string
	}{
		{"a mode the API refuses", []string{"tasks", "set", "3", "--mode", "safe"}, http.StatusBadRequest, "mode must be auto or full",
			`PATCH /api/v1/tasks/3 {"mode":"safe"}`},
		{"a host the API refuses", []string{"workspaces", "set", "docs", "--allowed-hosts", "bad host"}, http.StatusBadRequest,
			"allowed host bad host must be a host name or *.domain", `PATCH /api/v1/workspaces/docs {"allowed_hosts":["bad host"]}`},
		{"an unknown task", []string{"tasks", "set", "99", "--mode", "auto"}, http.StatusNotFound, "task not found",
			`PATCH /api/v1/tasks/99 {"mode":"auto"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newErrorServer(t, tc.status, tc.message)
			code, stdout, stderr := run(t, s.URL, "ak_test_key", tc.args...)
			if code != 1 || !strings.Contains(stdout+stderr, tc.message) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want 1 and %q", code, stdout, stderr, tc.message)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.sent) != 1 || s.sent[0] != tc.sent {
				t.Fatalf("sent %q, want the one request %q", s.sent, tc.sent)
			}
		})
	}
}
