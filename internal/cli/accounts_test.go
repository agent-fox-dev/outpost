package cli_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// fixtureValue is the value of every secret a fixture sets.
const fixtureValue = "secret-value"

// writeFile writes content to a new file in a temporary directory and
// returns its path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// registerWorkspace registers a plain Git workspace of the name, on a new
// repository served over HTTP, through the Admin's key.
func registerWorkspace(t *testing.T, s *servertest.Server, adminKey, name string) {
	t.Helper()
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", gitrepo.New(t))
	r := s.Do(t, http.MethodPost, "/api/v1/workspaces", adminKey, map[string]any{
		"name": name, "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "true", "image": "registry.test/" + name + ":1",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering workspace %s: status %d: %s", name, r.Status, r.Body)
	}
}

func TestAccountCommands_CallTheirEndpoints(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	s := servertest.New(t, servertest.WithRecorder())
	_, adminKey := s.AdminKey(t)
	registerWorkspace(t, s, adminKey, "web")
	registerWorkspace(t, s, adminKey, "docs")

	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"accounts add with the credential on stdin", func(*testing.T) fixture {
			return fixture{args: []string{"accounts", "add", "--agent", "codex", "--kind", "api_key", "--name", "n"}, key: adminKey, stdin: "v\n",
				method: http.MethodPost, path: "/api/v1/me/accounts", body: `{"agent":"codex","kind":"api_key","name":"n","credential":"v"}`, created: "id"}
		}},
		{"accounts add with the credential in a file", func(t *testing.T) fixture {
			file := writeFile(t, "sk-file-credential-0123\n")
			return fixture{args: []string{"accounts", "add", "--agent", "claude-code", "--kind", "subscription", "--name", "mine", "--from-file", file}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/me/accounts", body: `{"agent":"claude-code","kind":"subscription","name":"mine","credential":"sk-file-credential-0123"}`,
				hidden: "sk-file-credential-0123", created: "id"}
		}},
		{"accounts list", func(t *testing.T) fixture {
			id := s.ConnectAccount(t, adminKey, "codex", "api_key", "listed").ID
			return fixture{args: []string{"accounts", "list"}, key: adminKey, method: http.MethodGet, path: "/api/v1/me/accounts",
				hidden: servertest.AccountCredential("listed"), names: id}
		}},
		{"accounts remove", func(t *testing.T) fixture {
			id := s.ConnectAccount(t, adminKey, "codex", "api_key", "removed").ID
			return fixture{args: []string{"accounts", "remove", id}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/me/accounts/" + id, names: id, noBody: true}
		}},
		{"team keys add with the credential on stdin", func(*testing.T) fixture {
			return fixture{args: []string{"team", "keys", "add", "--agent", "codex", "--name", "k"}, key: adminKey, stdin: "v\r\n",
				method: http.MethodPost, path: "/api/v1/team/keys", body: `{"agent":"codex","name":"k","credential":"v"}`, created: "id"}
		}},
		{"team keys list", func(t *testing.T) fixture {
			id := s.AddTeamKey(t, adminKey, "codex", "listed").ID
			return fixture{args: []string{"team", "keys", "list"}, key: adminKey, method: http.MethodGet, path: "/api/v1/team/keys",
				hidden: servertest.TeamKeyCredential("codex", "listed"), names: id}
		}},
		{"team keys remove", func(t *testing.T) fixture {
			id := s.AddTeamKey(t, adminKey, "codex", "removed").ID
			return fixture{args: []string{"team", "keys", "remove", id}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/team/keys/" + id, names: id, noBody: true}
		}},
		{"secrets set with the value on stdin", func(*testing.T) fixture {
			return fixture{args: []string{"secrets", "set", "API_TOKEN"}, key: adminKey, stdin: "tok \n\n",
				method: http.MethodPut, path: "/api/v1/me/secrets/API_TOKEN", body: `{"value":"tok \n"}`, names: "API_TOKEN", noBody: true}
		}},
		{"secrets set with the value in a file", func(t *testing.T) fixture {
			return fixture{args: []string{"secrets", "set", "FROM_FILE", "--from-file", writeFile(t, "f\n")}, key: adminKey,
				method: http.MethodPut, path: "/api/v1/me/secrets/FROM_FILE", body: `{"value":"f"}`, names: "FROM_FILE", noBody: true}
		}},
		{"secrets set keeps the value out of the output", func(*testing.T) fixture {
			return fixture{args: []string{"secrets", "set", "HIDDEN"}, key: adminKey, stdin: "personal-secret-value-4567\n",
				method: http.MethodPut, path: "/api/v1/me/secrets/HIDDEN", body: `{"value":"personal-secret-value-4567"}`,
				hidden: "personal-secret-value-4567", names: "HIDDEN", noBody: true}
		}},
		{"secrets list", func(t *testing.T) fixture {
			s.SetSecret(t, adminKey, "/api/v1/me/secrets", "LISTED", fixtureValue)
			return fixture{args: []string{"secrets", "list"}, key: adminKey, method: http.MethodGet, path: "/api/v1/me/secrets",
				hidden: fixtureValue, names: "LISTED"}
		}},
		{"secrets delete", func(t *testing.T) fixture {
			s.SetSecret(t, adminKey, "/api/v1/me/secrets", "DELETED", fixtureValue)
			return fixture{args: []string{"secrets", "delete", "DELETED"}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/me/secrets/DELETED", names: "DELETED", noBody: true}
		}},
		{"team secrets set with the value on stdin", func(*testing.T) fixture {
			return fixture{args: []string{"team", "secrets", "set", "TEAM_TOKEN"}, key: adminKey, stdin: "team-secret-value-8901\r\n",
				method: http.MethodPut, path: "/api/v1/team/secrets/TEAM_TOKEN", body: `{"value":"team-secret-value-8901"}`,
				hidden: "team-secret-value-8901", names: "TEAM_TOKEN", noBody: true}
		}},
		{"team secrets set for workspaces", func(*testing.T) fixture {
			return fixture{args: []string{"team", "secrets", "set", "SCOPED", "--workspace", "web", "--workspace", "docs"}, key: adminKey, stdin: "scoped-value-2345\n",
				method: http.MethodPut, path: "/api/v1/team/secrets/SCOPED", body: `{"value":"scoped-value-2345","workspaces":["web","docs"]}`,
				hidden: "scoped-value-2345", names: "SCOPED", noBody: true}
		}},
		{"team secrets list", func(t *testing.T) fixture {
			s.SetSecret(t, adminKey, "/api/v1/team/secrets", "TEAM_LISTED", fixtureValue)
			return fixture{args: []string{"team", "secrets", "list"}, key: adminKey, method: http.MethodGet, path: "/api/v1/team/secrets",
				hidden: fixtureValue, names: "TEAM_LISTED"}
		}},
		{"team secrets delete", func(t *testing.T) fixture {
			s.SetSecret(t, adminKey, "/api/v1/team/secrets", "TEAM_DELETED", fixtureValue)
			return fixture{args: []string{"team", "secrets", "delete", "TEAM_DELETED"}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/team/secrets/TEAM_DELETED", names: "TEAM_DELETED", noBody: true}
		}},
		{"session-preview", func(t *testing.T) fixture {
			id := s.ConnectAccount(t, adminKey, "codex", "api_key", "previewed").ID
			return fixture{args: []string{"session-preview", "--agent", "codex"}, key: adminKey,
				method: http.MethodGet, path: "/api/v1/me/session-preview", query: "agent=codex",
				hidden: servertest.AccountCredential("previewed"), names: id}
		}},
		{"session-preview in a workspace", func(t *testing.T) fixture {
			id := s.ConnectAccount(t, adminKey, "codex", "api_key", "in-web").ID
			return fixture{args: []string{"session-preview", "--agent", "codex", "--workspace", "web"}, key: adminKey,
				method: http.MethodGet, path: "/api/v1/me/session-preview", query: "agent=codex&workspace=web",
				hidden: servertest.AccountCredential("in-web"), names: id}
		}},
		{"audit", func(t *testing.T) fixture {
			s.SetSecret(t, adminKey, "/api/v1/team/secrets", "AUDITED", fixtureValue)
			return fixture{args: []string{"audit", "--action", "secret.set", "--limit", "5"}, key: adminKey,
				method: http.MethodGet, path: "/api/v1/team/audit", query: "action=secret.set&limit=5", names: "AUDITED"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, s, tc.setup) })
	}
}

func TestAccountCommands_RefuseValuesOnTheCommandLine(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	s := servertest.New(t, servertest.WithRecorder())
	_, adminKey := s.AdminKey(t)
	empty := writeFile(t, "")

	cases := []struct {
		name  string
		args  []string
		stdin string
		want  string
	}{
		{"accounts add with empty stdin", []string{"accounts", "add", "--agent", "codex", "--kind", "api_key", "--name", "n"}, "", "no value on stdin"},
		{"accounts add with a line break on stdin", []string{"accounts", "add", "--agent", "codex", "--kind", "api_key", "--name", "n"}, "\n", "no value on stdin"},
		{"secrets set with empty stdin", []string{"secrets", "set", "NAME"}, "", "no value on stdin"},
		{"team keys add with empty stdin", []string{"team", "keys", "add", "--agent", "codex", "--name", "n"}, "", "no value on stdin"},
		{"team secrets set from an empty file", []string{"team", "secrets", "set", "NAME", "--from-file", empty}, "v\n", empty + ": empty file"},
		{"accounts add with the value as an argument", []string{"accounts", "add", "--agent", "codex", "--kind", "api_key", "--name", "n", "VALUE"}, "v\n", "accepts 0 arg(s)"},
		{"team keys add with the value as an argument", []string{"team", "keys", "add", "--agent", "codex", "--name", "n", "VALUE"}, "v\n", "accepts 0 arg(s)"},
		{"secrets set with the value as an argument", []string{"secrets", "set", "NAME", "VALUE"}, "v\n", "accepts 1 arg(s)"},
		{"team secrets set with the value as an argument", []string{"team", "secrets", "set", "NAME", "VALUE"}, "v\n", "accepts 1 arg(s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mark := len(s.Recorder.Exchanges())
			stdout, stderr, err := execute(t, s.URL, adminKey, tc.stdin, tc.args...)
			if code := apikit.CLIExitCode(err); code != 2 {
				t.Fatalf("exit code %d, want 2 (error %v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not hold %q", err.Error(), tc.want)
			}
			if sent := s.Recorder.Exchanges()[mark:]; len(sent) != 0 {
				t.Fatalf("the command sent %d requests, want none: first %s %s", len(sent), sent[0].Method, sent[0].Path)
			}
		})
	}
}

func TestAccountCommands_ReportAPIErrors(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "mem")
	cases := []struct {
		name    string
		key     string // the Member's key when empty
		args    []string
		stdin   string
		status  int
		message string
	}{
		{"a session preview with no account", "", []string{"session-preview", "--agent", "claude-code"}, "", http.StatusConflict, "connect an account for claude-code"},
		{"a Member adding a team key", "", []string{"team", "keys", "add", "--agent", "codex", "--name", "n"}, "k\n", http.StatusForbidden, "forbidden"},
		{"deleting a secret that does not exist", "", []string{"secrets", "delete", "MISSING"}, "", http.StatusNotFound, "secret not found"},
		{"a team secret for an unknown workspace", adminKey, []string{"team", "secrets", "set", "X", "--workspace", "nope"}, "v\n", http.StatusBadRequest, "unknown workspace nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			if key == "" {
				key = memberKey
			}
			code, stdout, _ := runIn(t, s.URL, key, tc.stdin, tc.args...)
			if code != 1 {
				t.Fatalf("exit code %d, want 1\nstdout:\n%s", code, stdout)
			}
			if !strings.Contains(stdout, tc.message) {
				t.Fatalf("stdout does not carry %q:\n%s", tc.message, stdout)
			}
			code, stdout, _ = runIn(t, s.URL, key, tc.stdin, append(tc.args, "--json")...)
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
