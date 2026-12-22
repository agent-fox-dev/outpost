package cli_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegitlab"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// healthCommand is the health command of every workspace the tests
// register: each repository holds README.md on main.
const healthCommand = "test -f README.md"

// docsIssue is the open issue of the Parley workspace docs.
const docsIssue = "Fix the docs build"

// workspaceFixture is a recording test server on the local test engine
// with the plain Git workspace web and the Parley workspace docs
// registered, and the hubs beside it.
type workspaceFixture struct {
	s                 *servertest.Server
	parley            *fakeparley.Hub
	github            *fakegithub.Hub
	adminID, adminKey string
	memberKey         string
}

func newWorkspaceFixture(t *testing.T) *workspaceFixture {
	t.Helper()
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	f := &workspaceFixture{s: servertest.New(t, servertest.WithRecorder()), parley: fakeparley.New(t), github: fakegithub.New(t)}
	f.adminID, f.adminKey = f.s.AdminKey(t)
	_, f.memberKey = f.s.MakeMember(t, "mia")

	f.mustRegister(t, workspaceBody("web", "git", serveRepo(t).RepoURL()))
	f.addParleyWorkspace(t, "docs", true)
	f.parley.AddIssue("docs", fakeparley.Issue{Number: 7, Title: docsIssue})
	docs := workspaceBody("docs", "parley", "docs")
	docs["hub_url"] = f.parley.URL()
	docs["credential"] = f.parley.Token()
	f.mustRegister(t, docs)
	return f
}

// serveRepo serves a new repository, main with one commit adding
// README.md, over HTTP.
func serveRepo(t *testing.T, opts ...gitrepo.Option) *gitrepo.Server {
	t.Helper()
	return gitrepo.ServeHTTP(t, "127.0.0.1:0", gitrepo.New(t), opts...)
}

// imageFor is the image of the workspace name.
func imageFor(name string) string { return "registry.test/outpost/" + name + ":1" }

// workspaceBody is a registration body without a credential.
func workspaceBody(name, hubKind, repo string) map[string]any {
	return map[string]any{
		"name": name, "hub": hubKind, "repo": repo, "default_branch": "main",
		"health_command": healthCommand, "image": imageFor(name),
	}
}

// addParleyWorkspace adds the workspace slug to the Parley hub, its
// policy requiring Outpost's checks when requiring is set and none
// otherwise.
func (f *workspaceFixture) addParleyWorkspace(t *testing.T, slug string, requiring bool) {
	t.Helper()
	f.parley.AddWorkspace(t, slug)
	var checks []string
	if requiring {
		checks = hub.Checks
	}
	f.parley.SetPolicy(slug, fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: checks, FreshChecks: requiring}})
}

func (f *workspaceFixture) mustRegister(t *testing.T, body map[string]any) {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.adminKey, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("registering workspace %v: status %d: %s", body["name"], r.Status, r.Body)
	}
}

// protectQuery is the query of a request about the glob's protection.
func protectQuery(glob string) string { return url.Values{"glob": {glob}}.Encode() }

func TestWorkspaceCommands_CallTheirEndpoints(t *testing.T) {
	f := newWorkspaceFixture(t)
	s, adminKey := f.s, f.adminKey
	var made int
	// fresh is a workspace name not used before: each command runs twice.
	fresh := func(base string) string {
		made++
		return base + "-" + string(rune('a'+made))
	}
	unprotect := func(t *testing.T, glob string) {
		t.Helper()
		r := s.Do(t, http.MethodDelete, "/api/v1/workspaces/web/protected?"+protectQuery(glob), adminKey, nil)
		if r.Status != http.StatusNoContent && r.Status != http.StatusNotFound {
			t.Fatalf("unprotecting %s: status %d: %s", glob, r.Status, r.Body)
		}
	}

	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"register a plain Git workspace with nothing on stdin", func(t *testing.T) fixture {
			name, repo := fresh("site"), serveRepo(t).RepoURL()
			body, _ := json.Marshal(workspaceBody(name, "git", repo))
			return fixture{args: []string{"workspaces", "register", name, "--hub", "git", "--repo", repo, "--default-branch", "main",
				"--health", healthCommand, "--image", imageFor(name)}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/workspaces", body: string(body), created: "id"}
		}},
		{"register a Parley workspace with its credential in a file", func(t *testing.T) fixture {
			name := fresh("book")
			f.addParleyWorkspace(t, name, false)
			want := workspaceBody(name, "parley", name)
			want["hub_url"] = f.parley.URL()
			want["health_timeout_s"] = 30
			want["adopt_policy"] = true
			want["protected"] = []map[string]any{{"glob": "db/**", "approver": f.adminID}, {"glob": "x/**", "block": true}}
			want["credential"] = f.parley.Token()
			body, _ := json.Marshal(want)
			return fixture{args: []string{"workspaces", "register", name, "--hub", "parley", "--repo", name, "--hub-url", f.parley.URL(),
				"--default-branch", "main", "--health", healthCommand, "--health-timeout", "30", "--image", imageFor(name), "--adopt-policy",
				"--protect", "db/**=" + f.adminID, "--protect-block", "x/**", "--credential-file", writeFile(t, f.parley.Token()+"\n")}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/workspaces", body: string(body), hidden: f.parley.Token(), created: "id"}
		}},
		{"register a GitHub repository with its credential on stdin", func(t *testing.T) fixture {
			name := fresh("app")
			full := "acme/" + name
			f.github.AddRepo(t, full)
			want := workspaceBody(name, "github", full)
			want["hub_url"] = f.github.URL()
			want["accept_weak_policy"] = true
			want["credential"] = f.github.Token()
			body, _ := json.Marshal(want)
			return fixture{args: []string{"workspaces", "register", name, "--hub", "github", "--repo", full, "--hub-url", f.github.URL(),
				"--default-branch", "main", "--health", healthCommand, "--image", imageFor(name), "--accept-weak-policy"}, key: adminKey,
				stdin: f.github.Token() + "\r\n", method: http.MethodPost, path: "/api/v1/workspaces", body: string(body),
				hidden: f.github.Token(), created: "id"}
		}},
		{"register a GitLab project with its token on stdin", func(t *testing.T) fixture {
			name := fresh("gl")
			path := "grp/" + name
			lab := fakegitlab.New(t)
			lab.SetToken("tok")
			lab.AddProject(t, path).Commit(t, "main", map[string]string{"README.md": "# x\n"}, "readme")
			want := workspaceBody(name, "gitlab", path)
			want["hub_url"] = lab.APIURL()
			want["accept_weak_policy"] = true
			want["credential"] = "tok"
			body, _ := json.Marshal(want)
			return fixture{args: []string{"workspaces", "register", name, "--hub", "gitlab", "--repo", path, "--hub-url", lab.APIURL(),
				"--default-branch", "main", "--health", healthCommand, "--image", imageFor(name), "--accept-weak-policy"}, key: adminKey,
				stdin: "tok\n", method: http.MethodPost, path: "/api/v1/workspaces", body: string(body), hidden: "tok", created: "id"}
		}},
		{"list", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "list"}, key: f.memberKey, method: http.MethodGet, path: "/api/v1/workspaces", names: "docs"}
		}},
		{"show", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "show", "web"}, key: f.memberKey, method: http.MethodGet, path: "/api/v1/workspaces/web", names: "web"}
		}},
		{"set paused", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "set", "web", "--paused"}, key: adminKey,
				method: http.MethodPatch, path: "/api/v1/workspaces/web", body: `{"paused":true}`, names: "web"}
		}},
		{"set every setting", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "set", "web", "--resumed", "--model", "planner=big-model@acme", "--model", "reviewer=small-model",
				"--health", healthCommand, "--health-timeout", "90", "--image", imageFor("web")}, key: adminKey,
				method: http.MethodPatch, path: "/api/v1/workspaces/web",
				body: `{"paused":false,"models":{"planner":{"model":"big-model","provider":"acme"},"reviewer":{"model":"small-model"}},` +
					`"health_command":"` + healthCommand + `","health_timeout_s":90,"image":"` + imageFor("web") + `"}`, names: "web"}
		}},
		{"recheck", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "recheck", "web"}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/workspaces/web/recheck", names: "web"}
		}},
		{"protect for an approver", func(t *testing.T) fixture {
			unprotect(t, "db/**")
			return fixture{args: []string{"workspaces", "protect", "web", "db/**", "--approver", f.adminID}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/workspaces/web/protected", body: `{"glob":"db/**","approver":"` + f.adminID + `"}`, names: "db/**"}
		}},
		{"protect blocked", func(t *testing.T) fixture {
			unprotect(t, "x/**")
			return fixture{args: []string{"workspaces", "protect", "web", "x/**", "--block"}, key: adminKey,
				method: http.MethodPost, path: "/api/v1/workspaces/web/protected", body: `{"glob":"x/**","block":true}`, names: "x/**"}
		}},
		{"unprotect", func(t *testing.T) fixture {
			unprotect(t, "db/**")
			r := s.Do(t, http.MethodPost, "/api/v1/workspaces/web/protected", adminKey, map[string]any{"glob": "db/**", "block": true})
			if r.Status != http.StatusCreated {
				t.Fatalf("protecting db/**: status %d: %s", r.Status, r.Body)
			}
			return fixture{args: []string{"workspaces", "unprotect", "web", "db/**"}, key: adminKey,
				method: http.MethodDelete, path: "/api/v1/workspaces/web/protected", query: protectQuery("db/**"), names: "db/**", noBody: true}
		}},
		{"issues", func(*testing.T) fixture {
			return fixture{args: []string{"workspaces", "issues", "docs"}, key: f.memberKey,
				method: http.MethodGet, path: "/api/v1/workspaces/docs/issues", names: docsIssue}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, s, tc.setup) })
	}
}

func TestWorkspaceCommands_ReportAPIErrors(t *testing.T) {
	f := newWorkspaceFixture(t)
	repo := serveRepo(t).RepoURL()
	cases := []struct {
		name    string
		key     string
		args    []string
		status  int
		message string // what the error's message holds
	}{
		{"a registration whose health command fails", f.adminKey, []string{"workspaces", "register", "broken", "--hub", "git", "--repo", repo,
			"--default-branch", "main", "--health", "false", "--image", imageFor("broken")}, http.StatusBadRequest, "check health failed: exit code 1"},
		{"showing a workspace that does not exist", f.memberKey, []string{"workspaces", "show", "nope"}, http.StatusNotFound, "workspace not found"},
		{"a Member protecting a path", f.memberKey, []string{"workspaces", "protect", "web", "db/**", "--block"}, http.StatusForbidden, "forbidden"},
		{"the issues of a plain Git workspace", f.memberKey, []string{"workspaces", "issues", "web"}, http.StatusConflict,
			"capability issues unavailable: plain Git has no issues"},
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
			if code != 1 || json.Unmarshal([]byte(stdout), &env) != nil || env.Error.Code != tc.status || !strings.Contains(env.Error.Message, tc.message) {
				t.Fatalf("with --json: exit %d, stdout\n%s\nwant exit 1 and {error: {code: %d, message: %q...}}", code, stdout, tc.status, tc.message)
			}
		})
	}
}

func TestWorkspaceRegister_CredentialNeverAnArgument(t *testing.T) {
	f := newWorkspaceFixture(t)
	s := f.s
	register := func(name, hubKind, repo string, extra ...string) []string {
		args := []string{"workspaces", "register", name, "--hub", hubKind, "--repo", repo, "--default-branch", "main",
			"--health", healthCommand, "--image", imageFor(name)}
		switch hubKind {
		case "github":
			args = append(args, "--hub-url", f.github.URL())
		case "parley":
			args = append(args, "--hub-url", f.parley.URL())
		}
		return append(args, extra...)
	}
	empty := writeFile(t, "")

	t.Run("refused before any request", func(t *testing.T) {
		cases := []struct {
			name  string
			args  []string
			stdin string
			want  string
		}{
			{"github with nothing on stdin", register("gh", "github", "acme/gh"), "", "no credential on stdin"},
			{"github with a line break on stdin", register("gh", "github", "acme/gh"), "\n", "no credential on stdin"},
			{"parley with a CRLF on stdin", register("pa", "parley", "pa"), "\r\n", "no credential on stdin"},
			{"gitlab with nothing on stdin", register("gl", "gitlab", "grp/gl"), "", "no credential on stdin"},
			{"github with an empty credential file", register("gh", "github", "acme/gh", "--credential-file", empty), "tok\n", empty + ": empty file"},
			{"github with a credential flag", register("gh", "github", "acme/gh", "--credential", "TOKEN"), "tok\n", "unknown flag: --credential"},
			{"git with a credential flag", register("gi", "git", serveRepo(t).RepoURL(), "--credential", "TOKEN"), "", "unknown flag: --credential"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mark := len(s.Recorder.Exchanges())
				stdout, stderr, err := execute(t, s.URL, f.adminKey, tc.stdin, tc.args...)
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
	})

	t.Run("plain Git", func(t *testing.T) {
		cases := []struct {
			name           string
			stdin          string
			file           string // the credential file's content; none when empty
			credential     string // the credential the request carries; none when empty
			withCredential bool   // the repository's host demands the credential
		}{
			{name: "with nothing on stdin"},
			{name: "with a line break on stdin", stdin: "\n"},
			{name: "with a credential on stdin", stdin: "tok\r\n", credential: "tok", withCredential: true},
			{name: "with a credential in a file", stdin: "ignored\n", file: "file-cred\n", credential: "file-cred", withCredential: true},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var opts []gitrepo.Option
				if tc.withCredential {
					opts = append(opts, gitrepo.WithCredential("git", tc.credential))
				}
				name := "plain-" + string(rune('a'+i))
				var extra []string
				if tc.file != "" {
					extra = []string{"--credential-file", writeFile(t, tc.file)}
				}
				mark := len(s.Recorder.Exchanges())
				code, stdout, stderr := runIn(t, s.URL, f.adminKey, tc.stdin, register(name, "git", serveRepo(t, opts...).RepoURL(), extra...)...)
				if code != 0 {
					t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
				}
				sent := s.Recorder.Exchanges()[mark:]
				if len(sent) != 1 {
					t.Fatalf("the command sent %d requests, want 1", len(sent))
				}
				var body map[string]any
				if err := json.Unmarshal(sent[0].RequestBody, &body); err != nil {
					t.Fatalf("request body %s: %v", sent[0].RequestBody, err)
				}
				got, present := body["credential"]
				switch {
				case tc.credential == "" && present:
					t.Fatalf("the registration carries the credential %q, want none", got)
				case tc.credential != "" && got != tc.credential:
					t.Fatalf("the registration carries the credential %v, want %q", got, tc.credential)
				}
				if tc.credential != "" && strings.Contains(stdout+stderr, tc.credential) {
					t.Fatalf("the output shows the credential:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
				}
			})
		}
	})
}
