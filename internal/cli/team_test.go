package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/cli"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// run runs the outpost command tree in-process against the endpoint with the
// API key and nothing on standard input, and returns the exit code, stdout
// and stderr.
func run(t *testing.T, endpoint, key string, args ...string) (int, string, string) {
	t.Helper()
	return runIn(t, endpoint, key, "", args...)
}

// runIn is run with stdin as the command's standard input.
func runIn(t *testing.T, endpoint, key, stdin string, args ...string) (int, string, string) {
	t.Helper()
	stdout, stderr, err := execute(t, endpoint, key, stdin, args...)
	return apikit.CLIExitCode(err), stdout, stderr
}

// execute runs the outpost command tree in-process against the endpoint
// with the API key and stdin as its standard input, and returns stdout,
// stderr and the error the command tree returned.
func execute(t *testing.T, endpoint, key, stdin string, args ...string) (string, string, error) {
	t.Helper()
	root := cli.NewRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"--endpoint-url", endpoint, "--api-key", key}, args...))
	err := root.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// fixture is what one command needs: its arguments, the credential it runs
// with, and the request it must send.
type fixture struct {
	args    []string
	key     string
	stdin   string // the command's standard input
	method  string
	path    string
	query   string // the raw query string, "" for none
	body    string // the JSON request body, "" for none
	hidden  string // a value no output may show
	names   string // what the plain-text output must name
	noBody  bool   // the endpoint answers 204
	created string // set by a command whose answer names what it created
}

func TestCommands_CallTheirEndpoints(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	s := servertest.New(t, servertest.WithRecorder())
	_, adminKey := s.AdminKey(t)
	var people int
	newMember := func(t *testing.T) string {
		people++
		id, _ := s.MakeMember(t, "member-"+string(rune('a'+people)))
		return id
	}
	newOutsider := func(t *testing.T) string {
		people++
		login := "outsider-" + string(rune('a'+people))
		_, key := s.SignIn(t, login, login+"@example.com")
		return key
	}

	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"team show", func(*testing.T) fixture {
			return fixture{args: []string{"team", "show"}, key: adminKey, method: http.MethodGet, path: "/api/v1/team", names: servertest.TeamName}
		}},
		{"team invites create with flags", func(*testing.T) fixture {
			return fixture{args: []string{"team", "invites", "create", "--role", "admin", "--expires-days", "30"}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/team/invites", body: `{"role":"admin","expires_days":30}`, created: "id"}
		}},
		{"team invites create", func(*testing.T) fixture {
			return fixture{args: []string{"team", "invites", "create"}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/team/invites", body: `{}`, created: "id"}
		}},
		{"team invites list", func(t *testing.T) fixture {
			inv := s.CreateInvite(t, adminKey, "member")
			return fixture{args: []string{"team", "invites", "list"}, key: adminKey, method: http.MethodGet, path: "/api/v1/team/invites", names: inv.ID}
		}},
		{"team invites revoke", func(t *testing.T) fixture {
			inv := s.CreateInvite(t, adminKey, "member")
			return fixture{args: []string{"team", "invites", "revoke", inv.ID}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/team/invites/" + inv.ID, names: inv.ID, noBody: true}
		}},
		{"invites accept", func(t *testing.T) fixture {
			inv := s.CreateInvite(t, adminKey, "member")
			return fixture{args: []string{"invites", "accept", inv.Token}, key: newOutsider(t),
				method: http.MethodPost, path: "/api/v1/invites/" + inv.Token + "/accept", names: s.TeamID()}
		}},
		{"team members set-role admin", func(t *testing.T) fixture {
			id := newMember(t)
			return fixture{args: []string{"team", "members", "set-role", id, "admin"}, key: adminKey,
				method: http.MethodPatch, path: "/api/v1/team/members/" + id, body: `{"role":"admin"}`, names: id}
		}},
		{"team members set-role member", func(t *testing.T) fixture {
			id := newMember(t)
			return fixture{args: []string{"team", "members", "set-role", id, "member"}, key: adminKey,
				method: http.MethodPatch, path: "/api/v1/team/members/" + id, body: `{"role":"member"}`, names: id}
		}},
		{"team members remove", func(t *testing.T) fixture {
			id := newMember(t)
			return fixture{args: []string{"team", "members", "remove", id}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/team/members/" + id, names: id, noBody: true}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, s, tc.setup) })
	}
}

// checkCommand runs the command a fixture names twice, each time on a fresh
// fixture: with --json, asserting the one request it sends and that stdout is
// the answer's body; without, asserting plain text that names what it
// touched.
func checkCommand(t *testing.T, s *servertest.Server, setup func(*testing.T) fixture) {
	t.Helper()
	// With --json: one request as specified, the answer's body on stdout.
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
	if ex.Query != fx.query {
		t.Fatalf("query string %q, want %q", ex.Query, fx.query)
	}
	checkHidden(t, fx.hidden, stdout, stderr)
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

	// Without --json: plain text naming what the command touched.
	fx = setup(t)
	mark = len(s.Recorder.Exchanges())
	code, stdout, stderr = runIn(t, s.URL, fx.key, fx.stdin, fx.args...)
	if code != 0 {
		t.Fatalf("plain run: exit code %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	checkHidden(t, fx.hidden, stdout, stderr)
	if json.Valid([]byte(strings.TrimSpace(stdout))) {
		t.Fatalf("plain output is JSON:\n%s", stdout)
	}
	names := fx.names
	if fx.created != "" {
		var answer map[string]any
		_ = json.Unmarshal(s.Recorder.Exchanges()[mark].ResponseBody, &answer)
		names, _ = answer[fx.created].(string)
		for _, field := range []string{"token", "url"} {
			if v, _ := answer[field].(string); !strings.Contains(stdout, v) {
				t.Fatalf("plain output does not show the invite's %s:\n%s", field, stdout)
			}
		}
	}
	if names == "" || !strings.Contains(stdout, names) {
		t.Fatalf("plain output does not name %q:\n%s", names, stdout)
	}
}

// checkHidden fails the test when the output shows the hidden value.
func checkHidden(t *testing.T, hidden, stdout, stderr string) {
	t.Helper()
	if hidden != "" && strings.Contains(stdout+stderr, hidden) {
		t.Fatalf("the output shows the value %q:\nstdout:\n%s\nstderr:\n%s", hidden, stdout, stderr)
	}
}

func TestCommands_ReportAPIErrors(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	s := servertest.New(t)
	adminID, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "mem")
	cases := []struct {
		name    string
		key     string
		args    []string
		status  int
		message string
	}{
		{"a Member creating an invite", memberKey, []string{"team", "invites", "create"}, http.StatusForbidden, "forbidden"},
		{"accepting an unknown token", memberKey, []string{"invites", "accept", strings.Repeat("ab", 32)}, http.StatusNotFound, "invite not found"},
		{"the only Admin removing themself", adminKey, []string{"team", "members", "remove", adminID}, http.StatusConflict, "cannot remove the last admin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, _ := run(t, s.URL, tc.key, tc.args...)
			if code != 1 {
				t.Fatalf("exit code %d, want 1\nstdout:\n%s", code, stdout)
			}
			if !strings.Contains(stdout, tc.message) {
				t.Fatalf("stdout does not carry %q:\n%s", tc.message, stdout)
			}
			code, stdout, _ = run(t, s.URL, tc.key, append(tc.args, "--json")...)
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

func TestCommands_UnreachableServer(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	endpoint := servertest.ClosedPortURL(t)
	code, stdout, stderr := run(t, endpoint, "ak_00000000_0000", "team", "show")
	if code != 2 {
		t.Fatalf("exit code %d, want 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout+stderr, endpoint) {
		t.Fatalf("the output does not name %s:\nstdout:\n%s\nstderr:\n%s", endpoint, stdout, stderr)
	}
}
