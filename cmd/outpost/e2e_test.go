package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/testutil"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegitlab"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
	"github.com/agent-fox-dev/outpost/internal/web/webtest"
)

const e2eAdminEmail = "admin@example.com"

// joinedTeam is a running `outpost serve` whose team an invited person
// joined through the CLI.
type joinedTeam struct {
	d          installDirs
	s          *serving
	oauth      *testutil.FakeOAuth
	adminToken string
	memberID   string
	memberKey  string
}

// runCLI runs the outpost binary as the CLI against the server with the
// credential, with its own empty configuration directory and nothing on
// standard input.
func runCLI(t *testing.T, j *joinedTeam, credential string, args ...string) (int, string, string) {
	t.Helper()
	return runCLIIn(t, j, credential, "", args...)
}

// runCLIIn is runCLI with stdin as the CLI's standard input.
func runCLIIn(t *testing.T, j *joinedTeam, credential, stdin string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(outpostBin, append([]string{"--endpoint-url", j.s.url, "--api-key", credential}, args...)...)
	cmd.Env = outpostEnv(j.d, "AK_CONFIG_DIR="+t.TempDir())
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		if _, exited := err.(*exec.ExitError); !exited {
			t.Fatalf("running the CLI: %v", err)
		}
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// signIn completes a sign-in through the fake provider over HTTP and returns
// the user's id and API key.
func signIn(t *testing.T, j *joinedTeam, login, email string) (string, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"provider": "github", "code": j.oauth.Code(login, email), "redirect_uri": "http://localhost/callback",
	})
	resp, err := http.Post(j.s.url+"/api/v1/auth/callback", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var answer struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		APIKey struct {
			Key string `json:"key"`
		} `json:"api_key"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&answer) != nil {
		t.Fatalf("signing %s in: status %d", login, resp.StatusCode)
	}
	return answer.User.ID, answer.APIKey.Key
}

type cliTeam struct {
	Name    string `json:"name"`
	Members []struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Role     string `json:"role"`
	} `json:"members"`
}

func showTeam(t *testing.T, j *joinedTeam, credential string) cliTeam {
	t.Helper()
	code, stdout, stderr := runCLI(t, j, credential, "team", "show", "--json")
	var team cliTeam
	if code != 0 || json.Unmarshal([]byte(stdout), &team) != nil {
		t.Fatalf("outpost team show --json: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	return team
}

// startAndJoin runs the path from an empty data directory to an invited
// person who joined the team.
func startAndJoin(t *testing.T) *joinedTeam {
	t.Helper()
	return startAndJoinWith(t)
}

// startAndJoinWith is startAndJoin with the extra environment variables
// given to `outpost serve`.
func startAndJoinWith(t *testing.T, extraEnv ...string) *joinedTeam {
	t.Helper()
	return startAndJoinServing(t, nil, extraEnv...)
}

// startAndJoinServing is startAndJoinWith with extra arguments to
// `outpost serve`.
func startAndJoinServing(t *testing.T, args []string, extraEnv ...string) *joinedTeam {
	t.Helper()
	return startAndJoinOn(t, 0, args, extraEnv...)
}

// startAndJoinOn is startAndJoinServing listening on the port, 0 for any
// free one.
func startAndJoinOn(t *testing.T, port int, args []string, extraEnv ...string) *joinedTeam {
	t.Helper()
	return startAndJoinAt(t, port, "http://outpost.test", args, extraEnv...)
}

// startAndJoinAt is startAndJoinOn with the external URL, the server's
// own address where a browser signs in through the provider.
func startAndJoinAt(t *testing.T, port int, externalURL string, args []string, extraEnv ...string) *joinedTeam {
	t.Helper()
	j := &joinedTeam{d: newInstallDirs(t), oauth: testutil.NewFakeOAuth(t)}
	writeConfig(t, j.d, fmt.Sprintf(`[server]
port = %d
bind = "127.0.0.1"
external_url = %q

[[oauth.providers]]
name = "github"
client_id = "outpost-e2e"
client_secret = "outpost-e2e-secret"
authorize_url = %q
token_url = %q
userinfo_url = %q
`, port, externalURL, j.oauth.AuthorizeURL(), j.oauth.TokenURL(), j.oauth.UserinfoURL()))
	j.s = startServe(t, j.d, append([]string{"--admin-email", e2eAdminEmail}, args...), extraEnv...)
	tokens := adminTokenPattern.FindAllString(j.s.stdout.String(), -1)
	if len(tokens) != 1 {
		t.Fatalf("the first start printed %d admin tokens, want 1", len(tokens))
	}
	j.adminToken = tokens[0]

	code, stdout, stderr := runCLI(t, j, j.adminToken, "team", "invites", "create", "--json")
	var inv struct {
		Token string `json:"token"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &inv) != nil || inv.Token == "" {
		t.Fatalf("outpost team invites create --json: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	j.memberID, j.memberKey = signIn(t, j, "mia", "mia@example.com")
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "invites", "accept", inv.Token); code != 0 {
		t.Fatalf("outpost invites accept: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	return j
}

func TestE2E_InvitedPersonJoins(t *testing.T) {
	j := startAndJoin(t)

	team := showTeam(t, j, j.adminToken)
	listed := false
	for _, m := range team.Members {
		listed = listed || (m.ID == j.memberID && m.Role == "member")
	}
	if !listed {
		t.Fatalf("outpost team show does not list the invited person as a member: %+v", team)
	}
	code, stdout, stderr := runCLI(t, j, j.adminToken, "team", "invites", "list", "--json")
	var pending []any
	if code != 0 || json.Unmarshal([]byte(stdout), &pending) != nil || len(pending) != 0 {
		t.Fatalf("outpost team invites list --json: exit %d, want an empty list\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if n := len(adminTokenPattern.FindAllString(j.s.stdout.String(), -1)); n != 1 {
		t.Fatalf("the server's stdout held %d admin tokens, want 1", n)
	}
}

func TestE2E_RemoveMemberKeepsLastAdmin(t *testing.T) {
	j := startAndJoin(t)
	adminID, adminKey := signIn(t, j, "admin", e2eAdminEmail)

	if code, stdout, stderr := runCLI(t, j, adminKey, "team", "members", "remove", j.memberID); code != 0 {
		t.Fatalf("removing the member: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	req, _ := http.NewRequest(http.MethodGet, j.s.url+"/api/v1/team", nil)
	req.Header.Set("Authorization", "Bearer "+j.memberKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the removed member's API key answers %d, want 401", resp.StatusCode)
	}

	code, stdout, _ := runCLI(t, j, adminKey, "team", "members", "remove", adminID)
	if code != 1 || !strings.Contains(stdout, "cannot remove the last admin") {
		t.Fatalf("removing the only Admin: exit %d, stdout\n%s\nwant exit 1 and cannot remove the last admin", code, stdout)
	}
	team := showTeam(t, j, adminKey)
	if len(team.Members) != 1 || team.Members[0].ID != adminID || team.Members[0].Role != "admin" {
		t.Fatalf("the team is %+v, want the Admin alone with role admin", team.Members)
	}
}

// cliJSON runs the CLI with stdin and --json, fails the test unless it exits
// 0, decodes its stdout into v and returns stdout and stderr together.
func cliJSON(t *testing.T, j *joinedTeam, credential, stdin string, v any, args ...string) string {
	t.Helper()
	code, stdout, stderr := runCLIIn(t, j, credential, stdin, append(args, "--json")...)
	if code != 0 {
		t.Fatalf("outpost %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, stdout, stderr)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(stdout), v); err != nil {
			t.Fatalf("outpost %s --json: %v\n%s", strings.Join(args, " "), err, stdout)
		}
	}
	return stdout + stderr
}

// joinAnother has one more person accept an invite the admin token created,
// through the CLI, and returns their user id and API key.
func joinAnother(t *testing.T, j *joinedTeam, login string) (string, string) {
	t.Helper()
	var inv struct {
		Token string `json:"token"`
	}
	cliJSON(t, j, j.adminToken, "", &inv, "team", "invites", "create")
	id, key := signIn(t, j, login, login+"@example.com")
	if code, stdout, stderr := runCLI(t, j, key, "invites", "accept", inv.Token); code != 0 {
		t.Fatalf("outpost invites accept: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	return id, key
}

type preview struct {
	Account struct {
		Source string `json:"source"`
		ID     string `json:"id"`
		Agent  string `json:"agent"`
		Kind   string `json:"kind"`
		Name   string `json:"name"`
	} `json:"account"`
	Secrets []string `json:"secrets"`
}

func TestE2E_TeamKeyAndSecretsReachPreview(t *testing.T) {
	j := startAndJoin(t)
	adminID, adminKey := signIn(t, j, "admin", e2eAdminEmail)
	const (
		teamKey  = "sk-team-codex-7f3a9c2e51"
		npmToken = "npm-team-token-b81d44"
		ghToken  = "gh-member-token-0c9e27"
	)
	var outputs []string

	var key struct {
		ID string `json:"id"`
	}
	outputs = append(outputs, cliJSON(t, j, adminKey, teamKey+"\n", &key, "team", "keys", "add", "--agent", "codex", "--name", "ci"))
	if key.ID == "" {
		t.Fatal("outpost team keys add --json printed no id")
	}
	outputs = append(outputs, cliJSON(t, j, adminKey, npmToken+"\n", nil, "team", "secrets", "set", "NPM_TOKEN"))
	outputs = append(outputs, cliJSON(t, j, j.memberKey, ghToken+"\n", nil, "secrets", "set", "GH_TOKEN"))

	var p preview
	outputs = append(outputs, cliJSON(t, j, j.memberKey, "", &p, "session-preview", "--agent", "codex"))
	if p.Account.Source != "team" || p.Account.ID != key.ID || p.Account.Agent != "codex" || p.Account.Kind != "api_key" {
		t.Fatalf("the member's preview runs on %+v, want the team key %s", p.Account, key.ID)
	}
	if strings.Join(p.Secrets, ",") != "GH_TOKEN,NPM_TOKEN" {
		t.Fatalf("the member's preview gives the secrets %v, want [GH_TOKEN NPM_TOKEN]", p.Secrets)
	}

	var log struct {
		Entries []struct {
			Actor struct {
				Kind string `json:"kind"`
				ID   string `json:"id"`
			} `json:"actor"`
			Action  string `json:"action"`
			Subject struct {
				Kind string `json:"kind"`
				ID   string `json:"id"`
			} `json:"subject"`
		} `json:"entries"`
	}
	outputs = append(outputs, cliJSON(t, j, adminKey, "", &log, "audit"))
	found := map[string]string{}
	for _, e := range log.Entries {
		found[e.Action+" "+e.Subject.Kind+" "+e.Subject.ID] = e.Actor.Kind + ":" + e.Actor.ID
	}
	want := map[string]string{
		"team_key.add team_key " + key.ID:                      "member:" + adminID,
		"secret.set team_secret NPM_TOKEN":                     "member:" + adminID,
		"secret.set member_secret " + j.memberID + ":GH_TOKEN": "member:" + j.memberID,
	}
	for change, actor := range want {
		if found[change] != actor {
			t.Fatalf("the audit log has %q by %q, want by %q\nentries: %v", change, found[change], actor, found)
		}
	}

	values := []string{teamKey, npmToken, ghToken}
	for _, out := range outputs {
		for _, v := range values {
			if strings.Contains(out, v) {
				t.Fatalf("a CLI output holds the value %q:\n%s", v, out)
			}
		}
	}
	j.s.stop(t)
	if out := j.s.stdout.String() + j.s.stderr.String(); containsAny(out, values) {
		t.Fatalf("the server's output holds a value:\n%s", out)
	}
	files, err := os.ReadDir(j.d.data)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("the data directory is empty")
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(j.d.data, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range values {
			if bytes.Contains(b, []byte(v)) {
				t.Fatalf("%s holds the value %q", f.Name(), v)
			}
		}
	}
}

func containsAny(s string, values []string) bool {
	for _, v := range values {
		if strings.Contains(s, v) {
			return true
		}
	}
	return false
}

func TestE2E_SubscriptionStaysWithItsOwner(t *testing.T) {
	j := startAndJoin(t)
	ownerKey := j.memberKey
	_, otherKey := joinAnother(t, j, "noa")

	var account struct {
		ID string `json:"id"`
	}
	cliJSON(t, j, ownerKey, "claude-subscription-credential\n", &account,
		"accounts", "add", "--agent", "claude-code", "--kind", "subscription", "--name", "mine")

	ownPreview := func() {
		t.Helper()
		var p preview
		cliJSON(t, j, ownerKey, "", &p, "session-preview", "--agent", "claude-code")
		if p.Account.Source != "own" || p.Account.ID != account.ID || p.Account.Kind != "subscription" {
			t.Fatalf("the owner's preview runs on %+v, want their subscription %s", p.Account, account.ID)
		}
	}
	ownPreview()

	code, stdout, stderr := runCLI(t, j, otherKey, "session-preview", "--agent", "claude-code")
	if code != 1 || !strings.Contains(stdout, "connect an account for claude-code") {
		t.Fatalf("the other member's preview: exit %d\nstdout:\n%s\nstderr:\n%s\nwant exit 1 and connect an account for claude-code", code, stdout, stderr)
	}

	j.s.stop(t)
	j.s = startServe(t, j.d, nil)
	ownPreview()
}

// localEngineEnv selects the local test engine of a binary built with the
// tag e2e_local, so a workspace's health check runs on the host.
const localEngineEnv = "OUTPOST_ENGINE=local"

// workspaceView is the part of a workspace's answer the paths read.
type workspaceView struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	State          string   `json:"state"`
	StateReason    string   `json:"state_reason"`
	Guarantee      string   `json:"guarantee"`
	ItemsAllowed   bool     `json:"items_allowed"`
	ItemsReason    string   `json:"items_reason"`
	RequiredChecks []string `json:"required_checks"`
	ProtectedPaths []struct {
		ID     string `json:"id"`
		Glob   string `json:"glob"`
		Block  bool   `json:"block"`
		Origin string `json:"origin"`
	} `json:"protected_paths"`
}

// outpostChecks are the checks a hub's landing policy must require.
var outpostChecks = []string{"outpost-gate", "outpost-review", "outpost-release"}

// holdsAll reports whether every value of want is in got.
func holdsAll(got, want []string) bool {
	for _, w := range want {
		if !slices.Contains(got, w) {
			return false
		}
	}
	return true
}

// assertNotStored fails the test when the server's output or a file of the
// data directory holds the value.
func assertNotStored(t *testing.T, j *joinedTeam, value string) {
	t.Helper()
	if out := j.s.stdout.String() + j.s.stderr.String(); strings.Contains(out, value) {
		t.Fatalf("the server's output holds the hub token:\n%s", out)
	}
	files, err := os.ReadDir(j.d.data)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("the data directory is empty")
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(j.d.data, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(value)) {
			t.Fatalf("%s holds the hub token", f.Name())
		}
	}
}

func TestE2E_RegisterParleyWorkspace(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.SetPolicy("docs", fakeparley.Policy{Revision: 3, Default: fakeparley.Requirement{Checks: []string{"ci"}}})
	j := startAndJoinWith(t, localEngineEnv)
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)

	var registered workspaceView
	out := cliJSON(t, j, adminKey, p.Token()+"\n", &registered, "workspaces", "register", "docs",
		"--hub", "parley", "--repo", "docs", "--hub-url", p.URL(), "--default-branch", "main",
		"--health", "test -f README.md", "--image", "outpost-test-git",
		"--adopt-policy", "--protect-block", "secrets/**")
	if strings.Contains(out, p.Token()) {
		t.Fatalf("the CLI's output holds the hub token:\n%s", out)
	}
	if len(registered.ProtectedPaths) != 1 {
		t.Fatalf("the registration answered the protected paths %+v, want the one blocked path", registered.ProtectedPaths)
	}
	ruleID := registered.ProtectedPaths[0].ID

	policy := p.Policy("docs")
	if !holdsAll(policy.Default.Checks, outpostChecks) {
		t.Fatalf("the hub's policy default requires %v, want Outpost's checks among them", policy.Default.Checks)
	}
	var rule *fakeparley.Rule
	for i := range policy.Rules {
		if policy.Rules[i].Name == "outpost-"+ruleID {
			rule = &policy.Rules[i]
		}
	}
	if rule == nil || !slices.Equal(rule.Paths, []string{"secrets/**"}) || !rule.Require.Block {
		t.Fatalf("the hub's policy holds no blocking rule outpost-%s for secrets/**: %+v", ruleID, policy.Rules)
	}

	var list struct {
		Workspaces []workspaceView `json:"workspaces"`
	}
	cliJSON(t, j, j.memberKey, "", &list, "workspaces", "list")
	if len(list.Workspaces) != 1 {
		t.Fatalf("the member lists %d workspaces, want 1", len(list.Workspaces))
	}
	docs := list.Workspaces[0]
	if docs.Name != "docs" || docs.Guarantee != "nobody can bypass the policy" || docs.State != "green" {
		t.Fatalf("the member sees %+v, want docs, green, guaranteeing that nobody can bypass the policy", docs)
	}
	blocked := false
	for _, pp := range docs.ProtectedPaths {
		blocked = blocked || (pp.Glob == "secrets/**" && pp.Block && pp.Origin == "outpost")
	}
	if !blocked {
		t.Fatalf("the member's list shows the protected paths %+v, want the blocked secrets/**", docs.ProtectedPaths)
	}

	j.s.stop(t)
	assertNotStored(t, j, p.Token())
}

func TestE2E_RegisterGitHubWorkspaceWeakPolicy(t *testing.T) {
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/api")
	g.SetProtection("acme/api", "main", &fakegithub.Protection{Contexts: []string{"ci"}})
	j := startAndJoinWith(t, localEngineEnv)
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)

	var api workspaceView
	cliJSON(t, j, adminKey, g.Token()+"\n", &api, "workspaces", "register", "api",
		"--hub", "github", "--repo", "acme/api", "--hub-url", g.URL(), "--default-branch", "main",
		"--health", "test ! -e BROKEN", "--image", "outpost-test-git")
	if api.ItemsAllowed || api.ItemsReason != "branch protection does not require Outpost's checks" ||
		!slices.Equal(api.RequiredChecks, outpostChecks) {
		t.Fatalf("the weak workspace answered %+v, want it for tasks only, naming the checks to require", api)
	}

	repo.Commit(t, "main", map[string]string{"BROKEN": "the health command now fails\n"}, "Break the health command")
	cliJSON(t, j, adminKey, "", &api, "workspaces", "recheck", "api")
	if api.State != "red" || !strings.HasPrefix(api.StateReason, "check health failed") {
		t.Fatalf("the recheck answered state %q (%q), want red with check health failed", api.State, api.StateReason)
	}

	j.s.stop(t)
	j.s = startServe(t, j.d, nil, localEngineEnv)
	var shown workspaceView
	cliJSON(t, j, adminKey, "", &shown, "workspaces", "show", "api")
	if shown.State != "red" || shown.StateReason != api.StateReason {
		t.Fatalf("after a restart the workspace is %q (%q), want red (%q)", shown.State, shown.StateReason, api.StateReason)
	}
}

// taskView is the part of a task's answer the task paths read.
type taskView struct {
	Number int    `json:"number"`
	Branch string `json:"branch"`
	State  string `json:"state"`
}

// transcriptEvent is one event of a task's transcript as the API answers it.
type transcriptEvent struct {
	Seq    int            `json:"seq"`
	Kind   string         `json:"kind"`
	Author *string        `json:"author"`
	Data   map[string]any `json:"data"`
}

// taskServing starts `outpost serve` on the local engine, with the fake
// agent as claude and codex on every exec's PATH, the volumes under a
// directory of the test's own, and the extra environment; an Admin
// registers the git workspace web over a repository whose .agents/setup
// and .agents/resume echo their names, and the member holds a claude-code
// API key account. It returns the team and the volumes' directory.
func taskServing(t *testing.T, extraEnv ...string) (*joinedTeam, string) {
	t.Helper()
	return taskServingWith(t, nil, extraEnv...)
}

// taskServingWith is taskServing with extra arguments to `outpost serve`.
func taskServingWith(t *testing.T, args []string, extraEnv ...string) (*joinedTeam, string) {
	t.Helper()
	return taskServingOn(t, 0, args, extraEnv...)
}

// taskServingOn is taskServingWith listening on the port, 0 for any free
// one.
func taskServingOn(t *testing.T, port int, args []string, extraEnv ...string) (*joinedTeam, string) {
	t.Helper()
	return taskServingAt(t, port, "http://outpost.test", args, extraEnv...)
}

// taskServingAt is taskServingOn with the external URL.
func taskServingAt(t *testing.T, port int, externalURL string, args []string, extraEnv ...string) (*joinedTeam, string) {
	t.Helper()
	volumes := t.TempDir()
	env := append([]string{localEngineEnv, "OUTPOST_LOCAL_ENGINE_PATH=" + agenttest.Install(t), "TMPDIR=" + volumes}, extraEnv...)
	j := startAndJoinAt(t, port, externalURL, args, env...)
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)

	repo := gitrepo.New(t)
	repo.Commit(t, "main", map[string]string{
		".agents/setup":  "#!/bin/sh\necho setup\n",
		".agents/resume": "#!/bin/sh\necho resume\n[ -n \"$GH_TOKEN\" ] && echo GH_TOKEN given\n",
	}, "add the workspace scripts")
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	cliJSON(t, j, adminKey, "", nil, "workspaces", "register", "web",
		"--hub", "git", "--repo", srv.RepoURL(), "--default-branch", "main",
		"--health", "test -f README.md", "--image", "outpost-test-git")
	cliJSON(t, j, j.memberKey, "credential-mine\n", nil, "accounts", "add", "--agent", "claude-code", "--kind", "api_key", "--name", "mine")
	cliJSON(t, j, j.memberKey, "gh-member-token\n", nil, "secrets", "set", "GH_TOKEN")
	return j, volumes
}

// showTask answers `outpost tasks show <n> --json` as the credential.
func showTask(t *testing.T, j *joinedTeam, credential string, n int) taskView {
	t.Helper()
	var v taskView
	cliJSON(t, j, credential, "", &v, "tasks", "show", strconv.Itoa(n))
	return v
}

// waitTask polls `outpost tasks show` until the task is in the state.
func waitTask(t *testing.T, j *joinedTeam, credential string, n int, state string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		v := showTask(t, j, credential, n)
		if v.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %d is %s after 30 s, want %s", n, v.State, state)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// taskTranscript reads the whole transcript of the task through the CLI.
func taskTranscript(t *testing.T, j *joinedTeam, credential string, n int) []transcriptEvent {
	t.Helper()
	var page struct {
		Events []transcriptEvent `json:"events"`
	}
	cliJSON(t, j, credential, "", &page, "tasks", "transcript", strconv.Itoa(n), "--limit", "500")
	return page.Events
}

// taskVolume is the directory of the local engine's volume that holds a
// task's repository, among the volumes directory's; it fails unless
// exactly one does.
func taskVolume(t *testing.T, volumes string) string {
	t.Helper()
	repos, err := filepath.Glob(filepath.Join(volumes, "outpost-volume-*", "repo"))
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 {
		t.Fatalf("%d volumes hold a repository, want 1: %v", len(repos), repos)
	}
	return filepath.Dir(repos[0])
}

func TestE2E_TaskRunsAndTakesAQueuedMessage(t *testing.T) {
	j, volumes := taskServing(t)

	var created taskView
	cliJSON(t, j, j.memberKey, "", &created, "tasks", "create", "--workspace", "web",
		"--agent", "claude-code", "--model", "sonnet", "--prompt", "sleep 2")
	if created.Number != 1 || created.Branch != "outpost/1" {
		t.Fatalf("outpost tasks create answered %+v, want task 1 on outpost/1", created)
	}
	waitTask(t, j, j.memberKey, 1, "working")
	var sent struct {
		State string `json:"state"`
	}
	cliJSON(t, j, j.memberKey, "", &sent, "tasks", "send", "1", "and the docs")
	if sent.State != "queued" {
		t.Fatalf("the message sent while the agent works is %s, want queued", sent.State)
	}
	deadline := time.Now().Add(30 * time.Second)
	var events []transcriptEvent
	for {
		events = taskTranscript(t, j, j.memberKey, 1)
		results := 0
		for _, e := range events {
			if e.Kind == "result" {
				results++
			}
		}
		if results == 2 && showTask(t, j, j.memberKey, 1).State == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task did not answer both turns in 30 s: %+v", events)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The transcript in order, notices aside.
	type step struct{ kind, text string }
	var got []step
	for _, e := range events {
		switch e.Kind {
		case "script":
			got = append(got, step{"script", fmt.Sprint(e.Data["name"])})
		case "user", "agent":
			got = append(got, step{e.Kind, fmt.Sprint(e.Data["text"])})
		case "result":
			got = append(got, step{"result", fmt.Sprint(e.Data["is_error"])})
		}
	}
	want := []step{
		{"script", "setup"}, {"script", "resume"},
		{"user", "sleep 2"}, {"agent", "echo: sleep 2"}, {"result", "false"},
		{"user", "and the docs"}, {"agent", "echo: and the docs"}, {"result", "false"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the transcript holds, in order,\n  %v\nwant\n  %v\nevents: %+v", got, want, events)
	}
	for i, e := range events {
		if e.Seq != i+1 {
			t.Fatalf("event %d has seq %d, want %d", i, e.Seq, i+1)
		}
		if e.Kind == "user" && fmt.Sprint(e.Data["text"]) == "and the docs" && (e.Author == nil || *e.Author != j.memberID) {
			t.Fatalf("the message's author is %v, want the member %s", e.Author, j.memberID)
		}
		if e.Kind == "script" && e.Data["name"] == "resume" && !strings.Contains(fmt.Sprint(e.Data["output_tail"]), "GH_TOKEN given") {
			t.Fatalf("resume ran without the member's secret: %+v", e.Data)
		}
	}

	head := exec.Command("git", "-C", filepath.Join(taskVolume(t, volumes), "repo"), "rev-parse", "--abbrev-ref", "HEAD")
	out, err := head.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "outpost/1" {
		t.Fatalf("the task's repository is on %q (%v), want outpost/1", out, err)
	}
}

func TestE2E_AwakeLimitQueues(t *testing.T) {
	j, volumes := taskServing(t, "OUTPOST_MAX_AWAKE=1")

	create := func(prompt string) taskView {
		var v taskView
		cliJSON(t, j, j.memberKey, "", &v, "tasks", "create", "--workspace", "web",
			"--agent", "claude-code", "--model", "sonnet", "--prompt", prompt)
		return v
	}
	if first := create("first"); first.State != "starting" {
		t.Fatalf("task 1 is %s at its creation, want starting", first.State)
	}
	if second := create("second"); second.State != "queued" {
		t.Fatalf("task 2 is %s at its creation, want queued", second.State)
	}
	waitTask(t, j, j.memberKey, 1, "idle")
	if v := showTask(t, j, j.memberKey, 2); v.State != "queued" {
		t.Fatalf("task 2 is %s while task 1 is awake, want queued", v.State)
	}
	firstVolume := taskVolume(t, volumes)

	var archived taskView
	cliJSON(t, j, j.memberKey, "", &archived, "tasks", "archive", "1")
	if archived.State != "archived" {
		t.Fatalf("outpost tasks archive 1 answered %s, want archived", archived.State)
	}
	waitTask(t, j, j.memberKey, 2, "idle")
	answered := false
	for _, e := range taskTranscript(t, j, j.memberKey, 2) {
		answered = answered || (e.Kind == "agent" && e.Data["text"] == "echo: second")
	}
	if !answered {
		t.Fatal("task 2's transcript holds no answer to its prompt")
	}
	if v := showTask(t, j, j.memberKey, 1); v.State != "archived" {
		t.Fatalf("task 1 is %s, want archived", v.State)
	}
	if _, err := os.Stat(filepath.Join(firstVolume, "repo")); err != nil {
		t.Fatalf("task 1's volume is gone after its archive: %v", err)
	}
}

// cliProcess is the CLI running in the background.
type cliProcess struct {
	cmd    *exec.Cmd
	lines  chan string
	exited chan struct{}
}

// startCLI runs the outpost binary as the CLI against the server with the
// credential in the background; its standard output comes line by line on
// Lines. Stop interrupts it.
func startCLI(t *testing.T, j *joinedTeam, credential string, args ...string) *cliProcess {
	t.Helper()
	cmd := exec.Command(outpostBin, append([]string{"--endpoint-url", j.s.url, "--api-key", credential}, args...)...)
	cmd.Env = outpostEnv(j.d, "AK_CONFIG_DIR="+t.TempDir())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &cliProcess{cmd: cmd, lines: make(chan string, 1024), exited: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
		close(p.lines)
		_ = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.exited
	})
	return p
}

// Lines are the CLI's lines of standard output, closed when it ends.
func (p *cliProcess) Lines() <-chan string { return p.lines }

// Stop sends SIGINT and answers the exit code, failing after 10 s.
func (p *cliProcess) Stop(t *testing.T) int {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	for range p.lines {
	}
	select {
	case <-p.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the CLI did not exit within 10 s of SIGINT")
	}
	return p.cmd.ProcessState.ExitCode()
}

func TestE2E_EventsCommandInterrupted(t *testing.T) {
	j := startAndJoin(t)
	p := startCLI(t, j, j.memberKey, "events")
	time.Sleep(500 * time.Millisecond)
	if code := p.Stop(t); code != 0 {
		t.Fatalf("outpost events sent SIGINT exited %d, want 0", code)
	}
}

// streamed is one line `outpost events` printed.
type streamed struct {
	ID         int64          `json:"id"`
	Type       string         `json:"type"`
	TaskNumber int            `json:"task_number"`
	Data       map[string]any `json:"data"`
}

// readUntil reads the CLI's lines until one satisfies done, failing after
// 30 s, and answers every line read, that one included.
func readUntil(t *testing.T, p *cliProcess, done func(streamed) bool) []streamed {
	t.Helper()
	var got []streamed
	timeout := time.After(30 * time.Second)
	for {
		select {
		case line, ok := <-p.Lines():
			if !ok {
				t.Fatalf("outpost events ended after %+v", got)
			}
			var e streamed
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatalf("outpost events printed a line that is not one JSON object: %q", line)
			}
			got = append(got, e)
			if done(e) {
				return got
			}
		case <-timeout:
			t.Fatalf("outpost events printed %+v in 30 s, and not the line awaited", got)
		}
	}
}

func TestE2E_FollowAndCatchUp(t *testing.T) {
	j, _ := taskServing(t)
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web",
		"--agent", "claude-code", "--model", "sonnet", "--prompt", "sleep 2")

	first := startCLI(t, j, j.memberKey, "events", "--task", "1", "--after", "0")
	run1 := readUntil(t, first, func(e streamed) bool { return e.Type == "task.state" })
	if code := first.Stop(t); code != 0 {
		t.Fatalf("the first outpost events exited %d on SIGINT, want 0", code)
	}
	waitTask(t, j, j.memberKey, 1, "idle")

	last := run1[len(run1)-1].ID
	second := startCLI(t, j, j.memberKey, "events", "--task", "1", "--after", strconv.FormatInt(last, 10))
	run2 := readUntil(t, second, func(e streamed) bool { return e.Type == "task.state" && e.Data["to"] == "idle" })
	if code := second.Stop(t); code != 0 {
		t.Fatalf("the second outpost events exited %d on SIGINT, want 0", code)
	}
	end := run2[len(run2)-1].ID
	whole := startCLI(t, j, j.memberKey, "events", "--task", "1", "--after", "0")
	all := readUntil(t, whole, func(e streamed) bool { return e.ID == end })
	whole.Stop(t)

	ids := func(es []streamed) []int64 {
		var out []int64
		for _, e := range es {
			if e.TaskNumber != 1 {
				t.Fatalf("outpost events --task 1 printed an event of task %d: %+v", e.TaskNumber, e)
			}
			out = append(out, e.ID)
		}
		return out
	}
	joined := append(ids(run1), ids(run2)...)
	if !slices.Equal(joined, ids(all)) {
		t.Fatalf("the two runs printed\n  %v\nthen\n  %v\nwant together, once each and in order, every event stored\n  %v", ids(run1), ids(run2), ids(all))
	}
	if run2[0].ID <= last {
		t.Fatalf("the second run began at event %d, not after %d", run2[0].ID, last)
	}
}

func TestE2E_AgentUsesMCP(t *testing.T) {
	port := freePort(t)
	root := t.TempDir()
	j, _ := taskServingOn(t, port, []string{"--session-url", fmt.Sprintf("http://127.0.0.1:%d", port)},
		"OUTPOST_LOCAL_VOLUME_ROOT="+root)
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet",
		"--prompt", `mcp get_task {"number":1} ; mcp send_message {"number":1,"text":"hello"} ; mcp get_task {"number":2}`)
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet",
		"--prompt", "say 1")

	home := filepath.Join(root, "outpost-task-1", "home")
	var calls []agenttest.MCPCall
	deadline := time.Now().Add(30 * time.Second)
	for len(calls) < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the agent made %d MCP calls in 30 s, want 3: %+v", len(calls), calls)
		}
		time.Sleep(100 * time.Millisecond)
		rec, err := agenttest.ReadRecord(home)
		if err != nil {
			continue
		}
		calls = nil
		for _, r := range rec.Runs {
			calls = append(calls, r.MCP...)
		}
	}
	if c := calls[0]; c.Tool != "get_task" || c.Status != http.StatusOK || !strings.Contains(c.Answer, `\"number\":1`) || strings.Contains(c.Answer, `"isError":true`) {
		t.Fatalf("get_task of task 1 answered %+v, want task 1", c)
	}
	if c := calls[1]; c.Tool != "send_message" || c.Status != http.StatusOK || strings.Contains(c.Answer, `"isError":true`) {
		t.Fatalf("send_message to task 1 answered %+v, want the message sent", c)
	}
	if c := calls[2]; c.Tool != "get_task" || !strings.Contains(c.Answer, `"isError":true`) || !strings.Contains(c.Answer, "this token is limited to task 1") {
		t.Fatalf("get_task of task 2 answered %+v, want it refused: this token is limited to task 1", c)
	}

	deadline = time.Now().Add(30 * time.Second)
	for {
		found := false
		for _, e := range taskTranscript(t, j, j.memberKey, 1) {
			found = found || (e.Kind == "user" && fmt.Sprint(e.Data["text"]) == "hello" && e.Author != nil && *e.Author == j.memberID)
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("task 1's transcript holds no message hello authored by its owner after 30 s")
		}
		time.Sleep(100 * time.Millisecond)
	}

	token, err := os.ReadFile(filepath.Join(home, ".outpost", "token"))
	if err != nil {
		t.Fatal(err)
	}
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "archive", "1")
	req, _ := http.NewRequest(http.MethodGet, j.s.url+"/api/v1/tasks/1", nil)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the session token answers %d after the archive, want 401", resp.StatusCode)
	}
}

func TestE2E_ServeEndsOpenStreamsWhenItStops(t *testing.T) {
	j := startAndJoin(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, j.s.url+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+j.memberKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("opening the stream: status %d", resp.StatusCode)
	}
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()

	// An open stream must not hold the shutdown for the whole drain.
	start := time.Now()
	if err := j.s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-j.s.exited:
	case <-time.After(20 * time.Second):
		t.Fatal("outpost serve did not exit within 20 s of SIGTERM")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("outpost serve took %v to stop with a stream open, want under 5 s", took)
	}
}

// storedState reads task n's state from the install's SQLite file,
// read-only: through the API it would be a client action.
func storedState(t *testing.T, j *joinedTeam, n int) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(j.d.data, "apikit.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state string
	if err := db.QueryRow(`SELECT state FROM outpost_tasks WHERE number = ?`, n).Scan(&state); err != nil {
		return ""
	}
	return state
}

// storedQuery runs a query of one text value on the install's SQLite
// file, read-only; "" when it answers nothing.
func storedQuery(t *testing.T, j *joinedTeam, query string, args ...any) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(j.d.data, "apikit.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err := db.QueryRow(query, args...).Scan(&v); err != nil {
		return ""
	}
	return v
}

// awaitStored polls cond every 100 ms, failing the test after 30 s.
func awaitStored(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not after 30 s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// at answers the index of the first event of the kind whose text is text,
// -1 when there is none.
func at(events []transcriptEvent, kind, text string) int {
	for i, e := range events {
		if e.Kind == kind && fmt.Sprint(e.Data["text"]) == text {
			return i
		}
	}
	return -1
}

func TestE2E_SleepAndWake(t *testing.T) {
	root := t.TempDir()
	j, _ := taskServing(t, "OUTPOST_LOCAL_VOLUME_ROOT="+root,
		"OUTPOST_SLEEP_CHECK_EVERY=50ms", "OUTPOST_IDLE_SCALE=0.001")
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)
	port := freePort(t)
	repo := gitrepo.New(t)
	repo.Commit(t, "main", map[string]string{
		".agents/services.yaml": fmt.Sprintf("services:\n  - name: web\n    command: fakeweb %d\n    port: %d\n", port, port),
	}, "Declare the web service")
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	cliJSON(t, j, adminKey, "", nil, "workspaces", "register", "svc",
		"--hub", "git", "--repo", srv.RepoURL(), "--default-branch", "main",
		"--health", "test -f README.md", "--image", "outpost-test-git")

	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "svc",
		"--agent", "claude-code", "--model", "sonnet", "--prompt", "hello")
	home := filepath.Join(root, "outpost-task-1", "home")
	var token []byte
	awaitStored(t, "the first turn and the session token", func() bool {
		var err error
		token, err = os.ReadFile(filepath.Join(home, ".outpost", "token"))
		return err == nil && len(token) > 0 && storedQuery(t, j, `SELECT last_turn_end_at FROM outpost_tasks WHERE number = 1`) != ""
	})
	awaitStored(t, "the task asleep", func() bool { return storedState(t, j, 1) == "asleep" })

	if code, stdout, stderr := runCLI(t, j, j.memberKey, "tasks", "send", "1", "again"); code != 0 {
		t.Fatalf("outpost tasks send: exit %d\n%s\n%s", code, stdout, stderr)
	}
	awaitStored(t, "the woken turn's answer", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE kind = 'agent' AND data LIKE '%echo: again%' LIMIT 1`) != ""
	})

	events := taskTranscript(t, j, j.memberKey, 1)
	asleep, woken := at(events, "notice", "asleep after 5 minutes idle"), at(events, "notice", "woken by a message")
	user, answer := at(events, "user", "again"), at(events, "agent", "echo: again")
	if asleep < 0 || woken < asleep || user < woken || answer < user {
		t.Fatalf("the transcript holds asleep at %d, woken at %d, the message at %d and the answer at %d, want them in that order: %+v",
			asleep, woken, user, answer, events)
	}
	rec, err := agenttest.ReadRecord(home)
	if err != nil {
		t.Fatal(err)
	}
	answered := false
	for _, run := range rec.Runs {
		for _, m := range run.Messages {
			answered = answered || (m.Text == "again" && m.Ports[port])
		}
	}
	if !answered {
		t.Fatalf("the web service did not answer before the woken task's message: %+v", rec.Runs)
	}
	req, _ := http.NewRequest(http.MethodGet, j.s.url+"/api/v1/tasks/1", nil)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the first session's token answers %d after the wake, want 401", resp.StatusCode)
	}
}

func TestE2E_WaitForCI(t *testing.T) {
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/gh")
	sha := repo.Commit(t, "outpost/1", map[string]string{"work.txt": "done\n"}, "The task's work")
	port := freePort(t)
	j, _ := taskServingOn(t, port, []string{"--session-url", fmt.Sprintf("http://127.0.0.1:%d", port)},
		"OUTPOST_LOCAL_VOLUME_ROOT="+t.TempDir(), "OUTPOST_CI_POLL_EVERY=50ms", "OUTPOST_SLEEP_CHECK_EVERY=50ms", "OUTPOST_IDLE_SCALE=0.001")
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)
	cliJSON(t, j, adminKey, g.Token()+"\n", nil, "workspaces", "register", "gh",
		"--hub", "github", "--repo", "acme/gh", "--hub-url", g.URL(), "--default-branch", "main",
		"--health", "test -f README.md", "--image", "outpost-test-git")

	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "gh", "--agent", "claude-code", "--model", "sonnet",
		"--prompt", `mcp wait_for_ci {"number":1,"ref":"outpost/1"}`)
	awaitStored(t, "the wait", func() bool {
		return storedQuery(t, j, `SELECT state FROM outpost_ci_waits WHERE task_number = 1 AND sha = ?`, sha) == "waiting"
	})
	awaitStored(t, "the task asleep while CI runs", func() bool { return storedState(t, j, 1) == "asleep" })
	g.SetCheckRuns("acme/gh", sha, []fakegithub.CheckRun{{Name: "test", Status: "completed", Conclusion: "success"}})

	want := "CI for outpost/1 at " + sha[:7] + ": passed"
	awaitStored(t, "the CI result delivered", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE kind = 'agent' AND data LIKE ? LIMIT 1`, "%echo: "+want+"%") != ""
	})
	events := taskTranscript(t, j, j.memberKey, 1)
	woken, user := at(events, "notice", "woken by a CI result"), -1
	for i, e := range events {
		if e.Kind == "user" && strings.HasPrefix(fmt.Sprint(e.Data["text"]), want) && e.Author != nil && *e.Author == "outpost" {
			user = i
		}
	}
	if woken < 0 || user < woken {
		t.Fatalf("the notice woken by a CI result is at %d and the CI message by outpost at %d, want the notice first: %+v", woken, user, events)
	}
	if got := storedQuery(t, j, `SELECT state FROM outpost_ci_waits WHERE task_number = 1 AND sha = ?`, sha); got != "passed" {
		t.Fatalf("the wait is %q, want passed", got)
	}
}

func TestE2E_AskAndAnswer(t *testing.T) {
	port := freePort(t)
	root := t.TempDir()
	j, _ := taskServingOn(t, port, []string{"--session-url", fmt.Sprintf("http://127.0.0.1:%d", port)},
		"OUTPOST_LOCAL_VOLUME_ROOT="+root, "OUTPOST_SLEEP_CHECK_EVERY=50ms", "OUTPOST_IDLE_SCALE=0.001")
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet",
		"--prompt", `mcp request_human {"number":1,"kind":"confirm","question":"Ship it?"}`)
	awaitStored(t, "the request", func() bool {
		return storedQuery(t, j, `SELECT state FROM outpost_asks WHERE task_number = 1 AND text = 'Ship it?'`) == "open"
	})
	awaitStored(t, "the task asleep while nobody answers", func() bool { return storedState(t, j, 1) == "asleep" })

	var inbox struct {
		NeedsYou []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"needs_you"`
	}
	cliJSON(t, j, j.memberKey, "", &inbox, "inbox")
	if len(inbox.NeedsYou) != 1 || inbox.NeedsYou[0].Type != "request" || inbox.NeedsYou[0].Text != "Ship it?" {
		t.Fatalf("the member's inbox: %+v", inbox)
	}
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "answer", inbox.NeedsYou[0].ID, "yes"); code != 0 || !strings.Contains(stdout, "answered "+inbox.NeedsYou[0].ID) {
		t.Fatalf("outpost answer: exit %d\n%s\n%s", code, stdout, stderr)
	}
	const answer = `Answer to "Ship it?": yes`
	awaitStored(t, "the answer's turn", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE kind = 'agent' AND data LIKE ? LIMIT 1`, "%echo: Answer to%") != "" &&
			storedState(t, j, 1) == "idle"
	})

	events := taskTranscript(t, j, j.memberKey, 1)
	woken, user := at(events, "notice", "woken by an answer"), at(events, "user", answer)
	if woken < 0 || user < woken {
		t.Fatalf("the transcript holds the wake at %d and the answer at %d, want the answer after the wake: %+v", woken, user, events)
	}
	if a := events[user].Author; a == nil || *a != j.memberID {
		t.Fatalf("the answer's author is %v, want the member %s", a, j.memberID)
	}
	if got := storedQuery(t, j, `SELECT state FROM outpost_asks WHERE task_number = 1`); got != "answered" {
		t.Fatalf("the request is %s, want answered", got)
	}
	var task struct {
		Status string `json:"status"`
	}
	cliJSON(t, j, j.memberKey, "", &task, "tasks", "show", "1")
	if task.Status != "Idle" {
		t.Fatalf("the task's status is %q, want Idle", task.Status)
	}
}

// guardServing is taskServingOn with sessions reaching the server at its
// own address, the volumes under a root of the test's own, and the web
// workspace's reviewer model set; the fake reviewer of task 1 answers
// verdict. It returns the team and the volumes' root.
func guardServing(t *testing.T, verdict string) (*joinedTeam, string) {
	t.Helper()
	port := freePort(t)
	root := t.TempDir()
	j, _ := taskServingOn(t, port, []string{"--session-url", fmt.Sprintf("http://127.0.0.1:%d", port)}, "OUTPOST_LOCAL_VOLUME_ROOT="+root)
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)
	cliJSON(t, j, adminKey, "", nil, "workspaces", "set", "web", "--model", "reviewer=claude-haiku-4-5@anthropic")
	home := filepath.Join(root, "outpost-task-1", "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".fake-reviewer"), []byte(verdict), 0o644); err != nil {
		t.Fatal(err)
	}
	return j, root
}

// guardEvent waits for task n's guard event whose data holds every field
// given, and answers it.
func guardEvent(t *testing.T, j *joinedTeam, n int, fields map[string]any) transcriptEvent {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		for _, e := range taskTranscript(t, j, j.memberKey, n) {
			match := e.Kind == "guard"
			for k, v := range fields {
				match = match && fmt.Sprint(e.Data[k]) == fmt.Sprint(v)
			}
			if match {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %d's transcript holds no guard event %v after 30 s", n, fields)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// originMain is the commit of origin's main, as the task's repository
// sees it.
func originMain(t *testing.T, repo string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "ls-remote", "origin", "refs/heads/main").Output()
	if err != nil {
		t.Fatalf("git ls-remote: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestE2E_PushRefused(t *testing.T) {
	j, root := guardServing(t, "refuse")
	push := "GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.com GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@example.com " +
		"git commit -q --allow-empty -m x && git push origin HEAD:main"
	prompt, _ := json.Marshal(map[string]string{"command": push})
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet",
		"--mode", "auto", "--prompt", "tool Bash "+string(prompt))

	held := guardEvent(t, j, 1, map[string]any{"kind": "push", "state": "held", "summary": push})
	guardEvent(t, j, 1, map[string]any{"id": held.Data["id"], "state": "asked"})
	repo := filepath.Join(root, "outpost-task-1", "repo")
	before := originMain(t, repo)

	// The member finds the request in the inbox and answers no.
	var request string
	deadline := time.Now().Add(30 * time.Second)
	for request == "" {
		var inbox struct {
			NeedsYou []struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"needs_you"`
		}
		cliJSON(t, j, j.memberKey, "", &inbox, "inbox")
		for _, a := range inbox.NeedsYou {
			if strings.HasPrefix(a.Text, "Allow push: ") {
				request = a.ID
			}
		}
		if request == "" && time.Now().After(deadline) {
			t.Fatal("no request in the member's inbox after 30 s")
		}
		time.Sleep(100 * time.Millisecond)
	}
	cliJSON(t, j, j.memberKey, "", nil, "answer", request, "no")

	refused := guardEvent(t, j, 1, map[string]any{"id": held.Data["id"], "state": "refused", "by": "mia"})
	want := "refused by the reviewer: fake reviewer refuses; refused by mia"
	if fmt.Sprint(refused.Data["reason"]) != want {
		t.Fatalf("the refusal's reason %q, want %q", refused.Data["reason"], want)
	}
	waitTask(t, j, j.memberKey, 1, "idle")
	found := false
	for _, e := range taskTranscript(t, j, j.memberKey, 1) {
		found = found || (e.Kind == "tool" && strings.Contains(fmt.Sprint(e.Data["output"]), want))
	}
	if !found {
		t.Fatalf("no tool result holds the refusal %q", want)
	}
	if after := originMain(t, repo); after != before {
		t.Fatalf("origin's main moved from %s to %s", before, after)
	}
}

func TestE2E_WriteAllowed(t *testing.T) {
	j, root := guardServing(t, "allow")
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet",
		"--prompt", `tool Write {"file_path":"/outpost/home/note","content":"x"}`)
	held := guardEvent(t, j, 1, map[string]any{"kind": "write", "state": "held"})
	guardEvent(t, j, 1, map[string]any{"id": held.Data["id"], "state": "allowed", "by": "reviewer"})
	waitTask(t, j, j.memberKey, 1, "idle")
	if b, err := os.ReadFile(filepath.Join(root, "outpost-task-1", "home", "note")); err != nil || string(b) != "x" {
		t.Fatalf("the note holds %q (%v), want x", b, err)
	}
}

// driverServing is taskServing with b a member holding a claude-code API
// key account of their own, and mia's task 1, idle, shared with b as
// Driver. It returns the team, the volumes' directory, b's id and key and
// the id of b's account.
func driverServing(t *testing.T, extraEnv ...string) (*joinedTeam, string, string, string, string) {
	t.Helper()
	j, volumes := taskServing(t, extraEnv...)
	bID, bKey := joinAnother(t, j, "b")
	var account struct {
		ID string `json:"id"`
	}
	cliJSON(t, j, bKey, "credential-b\n", &account, "accounts", "add", "--agent", "claude-code", "--kind", "api_key", "--name", "b's")
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet", "--prompt", "hello")
	waitTask(t, j, j.memberKey, 1, "idle")
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "grant", "1", "b", "--role", "driver")
	return j, volumes, bID, bKey, account.ID
}

func TestE2E_DriveAndNote(t *testing.T) {
	j, _, bID, bKey, bAccount := driverServing(t, "OUTPOST_SLEEP_CHECK_EVERY=50ms", "OUTPOST_IDLE_SCALE=0.01")

	cliJSON(t, j, bKey, "", nil, "tasks", "send", "1", "from b")
	awaitStored(t, "b's turn's answer", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE kind = 'agent' AND data LIKE '%echo: from b%' LIMIT 1`) != ""
	})
	cliJSON(t, j, bKey, "", nil, "tasks", "note", "1", "use tabs")
	awaitStored(t, "the task asleep", func() bool { return storedState(t, j, 1) == "asleep" })
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "send", "1", "go")
	awaitStored(t, "the woken turn's answer", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE kind = 'agent' AND data LIKE '%echo: go%' LIMIT 1`) != ""
	})

	events := taskTranscript(t, j, j.memberKey, 1)
	byB, fromB := -1, at(events, "user", "from b")
	for i, e := range events {
		by, _ := e.Data["by"].(map[string]any)
		account, _ := e.Data["account"].(map[string]any)
		if e.Kind == "turn" && by["id"] == bID && by["username"] == "b" && account["id"] == bAccount && byB < 0 {
			byB = i
		}
	}
	if byB < 0 || fromB < byB || events[fromB].Author == nil || *events[fromB].Author != bID {
		t.Fatalf("the transcript holds b's turn at %d and b's message at %d, want the turn on b's account, then b's message: %+v", byB, fromB, events)
	}
	notes, gone := -1, at(events, "user", "go")
	for i, e := range events {
		text := fmt.Sprint(e.Data["text"])
		if e.Kind == "user" && strings.HasPrefix(text, "Notes for this session; follow them:") && strings.Contains(text, "\n- b: use tabs") {
			notes = i
		}
	}
	if notes < 0 || gone < notes || notes < at(events, "notice", "woken by a message") {
		t.Fatalf("the transcript holds the notes at %d and go at %d, want the notes first in the woken session: %+v", notes, gone, events)
	}
}

func TestE2E_TakeoverAndResume(t *testing.T) {
	j, volumes, _, bKey, _ := driverServing(t)

	var taken struct {
		Branch string `json:"branch"`
		Remote string `json:"remote"`
		Head   string `json:"head"`
	}
	cliJSON(t, j, bKey, "", &taken, "tasks", "takeover", "1")
	waitTask(t, j, bKey, 1, "held")

	clone := filepath.Join(t.TempDir(), "clone")
	gitIn := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=b", "GIT_AUTHOR_EMAIL=b@example.com", "GIT_COMMITTER_NAME=b", "GIT_COMMITTER_EMAIL=b@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitIn(".", "clone", "-q", "--branch", taken.Branch, taken.Remote, clone)
	if head := gitIn(clone, "rev-parse", "HEAD"); head != taken.Head {
		t.Fatalf("the branch is at %s after the takeover, want %s", head, taken.Head)
	}
	if err := os.WriteFile(filepath.Join(clone, "by-hand.txt"), []byte("by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(clone, "add", "by-hand.txt")
	gitIn(clone, "commit", "-q", "-m", "By hand")
	pushed := gitIn(clone, "rev-parse", "HEAD")
	gitIn(clone, "push", "-q", taken.Remote, "HEAD:"+taken.Branch)

	cliJSON(t, j, bKey, "", nil, "tasks", "resume", "1")
	waitTask(t, j, bKey, 1, "idle")
	if head := gitIn(filepath.Join(taskVolume(t, volumes), "repo"), "rev-parse", "HEAD"); head != pushed {
		t.Fatalf("the volume's repository is at %s after the resume, want the pushed %s", head, pushed)
	}
	if events := taskTranscript(t, j, j.memberKey, 1); at(events, "notice", "resumed by b at "+pushed[:7]) < 0 {
		t.Fatalf("the transcript lacks \"resumed by b at %s\": %+v", pushed[:7], events)
	}
}

// e2eSpecRoot is a spec root holding the active package 01_base.
var e2eSpecRoot = map[string]string{
	".specs/01_base/prd.md":            "---\nspec_id: \"01\"\nspec_name: \"base\"\ntitle: \"Base\"\nstatus: \"active\"\n---\n\n# Base\n\n## Intent\n\nThe base.\n",
	".specs/01_base/requirements.json": "{}\n",
	".specs/01_base/tasks.json":        "{}\n",
}

// itemView is the part of an item's answer the item paths read.
type itemView struct {
	Number  int    `json:"number"`
	State   string `json:"state"`
	Branch  string `json:"branch"`
	Package *struct {
		SpecDir string `json:"spec_dir"`
		Status  string `json:"status"`
	} `json:"package"`
}

// itemServing starts `outpost serve` on the local engine with the fake
// agent and the fake speca on every exec's PATH, the item loop ticking
// every 50 ms and the volumes under a directory of the test's own; the
// member holds a claude-code API key account. It returns the team, the
// Admin's key and the volumes' directory.
func itemServing(t *testing.T) (*joinedTeam, string, string) {
	t.Helper()
	volumes := t.TempDir()
	path := agenttest.Install(t) + string(os.PathListSeparator) + agenttest.InstallSpeca(t).Dir
	j := startAndJoinWith(t, localEngineEnv, "OUTPOST_LOCAL_ENGINE_PATH="+path, "OUTPOST_LOCAL_VOLUME_ROOT="+volumes,
		"OUTPOST_ITEM_TICK=50ms", "OUTPOST_ISSUE_TICK=50ms", "TMPDIR="+volumes)
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)
	cliJSON(t, j, j.memberKey, "credential-mine\n", nil, "accounts", "add", "--agent", "claude-code", "--kind", "api_key", "--name", "mine")
	return j, adminKey, volumes
}

// waitItem polls `outpost items show` until the item is in the state.
func waitItem(t *testing.T, j *joinedTeam, n int, state string) itemView {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var v itemView
		cliJSON(t, j, j.memberKey, "", &v, "items", "show", strconv.Itoa(n))
		if v.State == state {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("item %d is %s after 60 s, want %s", n, v.State, state)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// inboxDecisions are the decisions in the member's inbox.
func inboxDecisions(t *testing.T, j *joinedTeam) []string {
	t.Helper()
	var inbox struct {
		NeedsYou []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"needs_you"`
	}
	cliJSON(t, j, j.memberKey, "", &inbox, "inbox")
	var ids []string
	for _, e := range inbox.NeedsYou {
		if e.Type == "decision" {
			ids = append(ids, e.ID)
		}
	}
	return ids
}

// headMessage is the subject of the branch's head in the repository.
func headMessage(t *testing.T, repo *gitrepo.Repo, branch string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo.Dir, "log", "-1", "--format=%s", branch)
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("reading the head of %s: %v", branch, err)
	}
	return strings.TrimSpace(string(out))
}

// itemAwaitingPlan creates item 1, a feature of the git workspace w over a
// spec root, and waits until its plan decision is in the member's inbox;
// it returns the team, the workspace's repository and the decision's id.
func itemAwaitingPlan(t *testing.T) (*joinedTeam, *gitrepo.Repo, string) {
	t.Helper()
	j, adminKey, volumes := itemServing(t)
	repo := gitrepo.New(t)
	repo.Commit(t, "main", e2eSpecRoot, "add the spec root")
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	var w workspaceView
	cliJSON(t, j, adminKey, "", &w, "workspaces", "register", "w", "--hub", "git", "--repo", srv.RepoURL(),
		"--default-branch", "main", "--health", "test -f README.md", "--image", "outpost-test-git")
	if !w.ItemsAllowed {
		t.Fatalf("the workspace takes no items: %s", w.ItemsReason)
	}
	home := filepath.Join(volumes, "outpost-item-1", "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, agenttest.ReviewFile), []byte(`[{"verdict":"agree"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	text := filepath.Join(t.TempDir(), "item.md")
	if err := os.WriteFile(text, []byte("Greet the reader by name.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var created itemView
	cliJSON(t, j, j.memberKey, "", &created, "items", "create", "w", "--kind", "feature", "--title", "Greet", "--text-file", text)
	if created.Number != 1 || created.State != "planning" {
		t.Fatalf("outpost items create answered %+v, want item 1 planning", created)
	}
	var decisions []string
	awaitStored(t, "the plan decision", func() bool { decisions = inboxDecisions(t, j); return len(decisions) == 1 })
	return j, repo, decisions[0]
}

func TestE2E_ItemPlanned(t *testing.T) {
	j, repo, decision := itemAwaitingPlan(t)
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", decision, "approve"); code != 0 {
		t.Fatalf("outpost decide: exit %d\n%s\n%s", code, stdout, stderr)
	}
	ready := waitItem(t, j, 1, "ready")
	if ready.Package == nil || ready.Package.Status != "active" || ready.Package.SpecDir != ".specs/02_greeting" {
		t.Fatalf("the ready item's package is %+v", ready.Package)
	}
	if msg := headMessage(t, repo, "item-1"); msg != "chore: activate package 02_greeting" {
		t.Fatalf("the head of item-1 is %q, want the activation commit", msg)
	}
}

func TestE2E_WebTask(t *testing.T) {
	port := freePort(t)
	j, _ := taskServingAt(t, port, fmt.Sprintf("http://127.0.0.1:%d", port), nil)
	var created taskView
	cliJSON(t, j, j.memberKey, "", &created, "tasks", "create", "--workspace", "web",
		"--agent", "claude-code", "--model", "sonnet", "--prompt", "start")
	waitTask(t, j, j.memberKey, created.Number, "idle")

	b := webtest.Browser(t, j.s.url)
	j.oauth.Next("mia", "mia@example.com")
	b.Open("/ui/")
	b.ClickText("button", "Sign in with github")
	b.Until(`location.pathname === '/ui/tasks'`)
	var key string
	b.Eval(`localStorage.getItem('outpost.key') ?? ''`, &key)
	var who struct {
		Username string `json:"username"`
	}
	if status := getJSON(t, j.s.url+"/api/v1/user", key, &who); status != http.StatusOK || who.Username != "mia" {
		t.Fatalf("the key in localStorage answers %d as %q, want mia's", status, who.Username)
	}
	b.Open(fmt.Sprintf("/ui/tasks/%d", created.Number))
	b.WaitText("echo: start")
	b.Type("textarea[name=message]", "hi")
	b.ClickText("button", "Send")
	b.WaitText("echo: hi")
}

func TestE2E_WebDecision(t *testing.T) {
	j, _, _ := itemAwaitingPlan(t)
	b := webtest.Browser(t, j.s.url)
	b.SignIn(j.memberKey)
	b.Open("/ui/inbox")
	b.ClickText("[data-option]", "approve")
	waitItem(t, j, 1, "ready")
	b.WaitText("Nothing needs you")
}

func TestE2E_IssueReady(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/gh")
	repo.Commit(t, "main", e2eSpecRoot, "add the spec root")
	g.SetProtection("acme/gh", "main", &fakegithub.Protection{Contexts: outpostChecks})
	g.AddIssue("acme/gh", fakegithub.Issue{Number: 7, Title: "Fix y", Body: "y breaks"})
	var w workspaceView
	cliJSON(t, j, adminKey, g.Token()+"\n", &w, "workspaces", "register", "gh", "--hub", "github", "--repo", "acme/gh",
		"--hub-url", g.URL(), "--default-branch", "main", "--health", "test -f README.md", "--image", "outpost-test-git")
	if !w.ItemsAllowed {
		t.Fatalf("the workspace takes no items: %s", w.ItemsReason)
	}
	var created itemView
	cliJSON(t, j, j.memberKey, "", &created, "items", "create", "gh", "--kind", "defect", "--issue", "7", "--no-plan-approval")
	waitItem(t, j, created.Number, "ready")
	prompts, err := os.ReadFile(filepath.Join(volumes, "outpost-item-"+strconv.Itoa(created.Number), "home", agenttest.PromptsFile))
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(prompts), "\n")
	if !strings.HasPrefix(first, "/af-spec ") || !strings.Contains(first, " --defect") {
		t.Fatalf("the planner's prompt is %q, want af-spec with --defect", first)
	}
	if d := inboxDecisions(t, j); len(d) != 0 {
		t.Fatalf("the inbox holds the decisions %v, want none", d)
	}
	if msg := headMessage(t, repo, "item-"+strconv.Itoa(created.Number)); msg != "chore: activate package 02_greeting" {
		t.Fatalf("the head of the item's branch is %q, want the activation commit", msg)
	}
}

// writeScripts writes the fake agent's and the fake speca's scripts in
// item n's HOME under the volumes, each a JSON value by file name.
func writeScripts(t *testing.T, volumes string, n int, scripts map[string]any) {
	t.Helper()
	home := filepath.Join(volumes, "outpost-item-"+strconv.Itoa(n), "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, v := range scripts {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// versionView is an element of `outpost items versions --json`.
type versionView struct {
	Version    int    `json:"version"`
	SHA        string `json:"sha"`
	HubVersion *int   `json:"hub_version"`
	Gate       string `json:"gate"`
	Review     string `json:"review"`
}

// itemVersions are item n's versions as `outpost items versions` lists
// them.
func itemVersions(t *testing.T, j *joinedTeam, n int) []versionView {
	t.Helper()
	var out []versionView
	cliJSON(t, j, j.memberKey, "", &out, "items", "versions", strconv.Itoa(n))
	return out
}

func TestE2E_ImplementAndReview(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	p := fakeparley.New(t)
	p.AddWorkspace(t, "web").Commit(t, gitrepo.DefaultBranch, e2eSpecRoot, "add the spec root")
	p.SetPolicy("web", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true}})
	var w workspaceView
	cliJSON(t, j, adminKey, p.Token()+"\n", &w, "workspaces", "register", "web", "--hub", "parley", "--repo", "web",
		"--hub-url", p.URL(), "--default-branch", "main", "--health", "test -f README.md", "--image", "outpost-test-git")
	if !w.ItemsAllowed {
		t.Fatalf("the workspace takes no items: %s", w.ItemsReason)
	}
	writeScripts(t, volumes, 1, map[string]any{
		agenttest.AfImplFile: []agenttest.AfImpl{{Files: map[string]*string{"greeting.txt": agenttest.Text("hello\n")}, Done: true},
			{Files: map[string]*string{"greeting.txt": agenttest.Text("hello, reader\n")}}},
		agenttest.GateFile:   []agenttest.Gate{{Verdict: "pass"}, {Verdict: "pass"}},
		agenttest.ReviewFile: []agenttest.ReviewAnswer{{Verdict: "object", Findings: []agenttest.ReviewFinding{{Text: "greet the reader"}}}, {Verdict: "agree"}},
	})
	var created itemView
	cliJSON(t, j, j.memberKey, "", &created, "items", "create", "web", "--kind", "change", "--package", "01")
	if created.Number != 1 || created.State != "ready" {
		t.Fatalf("outpost items create answered %+v, want item 1 ready", created)
	}

	waitItem(t, j, 1, "landing")
	versions := itemVersions(t, j, 1)
	if len(versions) != 2 || versions[1].Gate != "passed" || versions[1].Review != "passed" || versions[1].HubVersion == nil {
		t.Fatalf("outpost items versions listed %+v, want two, the second passing on a change version", versions)
	}
	passed := map[string]bool{}
	for _, r := range p.CheckReports("web") {
		if r.Version == *versions[1].HubVersion && r.Status == "passed" {
			passed[r.Name] = true
		}
	}
	if !passed["outpost-gate"] || !passed["outpost-review"] {
		t.Fatalf("the hub holds the checks %+v, want outpost-gate and outpost-review passed on change version %d",
			p.CheckReports("web"), *versions[1].HubVersion)
	}
}

func TestE2E_Blocked(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	repo := gitrepo.New(t)
	repo.Commit(t, "main", e2eSpecRoot, "add the spec root")
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	var w workspaceView
	cliJSON(t, j, adminKey, "", &w, "workspaces", "register", "w", "--hub", "git", "--repo", srv.RepoURL(),
		"--default-branch", "main", "--health", "test -f README.md", "--image", "outpost-test-git", "--protect-block", "secrets/**")
	if !w.ItemsAllowed {
		t.Fatalf("the workspace takes no items: %s", w.ItemsReason)
	}
	writeScripts(t, volumes, 1, map[string]any{
		agenttest.AfImplFile: []agenttest.AfImpl{{Files: map[string]*string{"secrets/k": agenttest.Text("k\n")}, Done: true},
			{Files: map[string]*string{"secrets/k": nil, "greeting.txt": agenttest.Text("hello\n")}}},
		agenttest.GateFile:   []agenttest.Gate{{Verdict: "pass"}},
		agenttest.ReviewFile: []agenttest.ReviewAnswer{{Verdict: "agree"}},
	})
	cliJSON(t, j, j.memberKey, "", nil, "items", "create", "w", "--kind", "change", "--package", "01")

	var decisions []string
	awaitStored(t, "the blocked decision", func() bool { decisions = inboxDecisions(t, j); return len(decisions) == 1 })
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", decisions[0], "revise", "--comment", "drop it"); code != 0 {
		t.Fatalf("outpost decide: exit %d\n%s\n%s", code, stdout, stderr)
	}
	var versions []versionView
	awaitStored(t, "version 2's gate", func() bool {
		versions = itemVersions(t, j, 1)
		return len(versions) == 2 && versions[1].Gate != "pending"
	})
	if versions[0].Gate != "blocked" || versions[1].Gate != "passed" {
		t.Fatalf("outpost items versions listed %+v, want version 1 blocked and version 2 gated", versions)
	}
	used, err := os.ReadFile(filepath.Join(volumes, "outpost-item-1", "home", agenttest.GateFile+".used"))
	if err != nil || strings.TrimSpace(string(used)) != "1" {
		t.Fatalf("the gate ran %q times, want once, on version 2 (%v)", used, err)
	}
}

// healthScript writes, under a directory of the test's own, a health
// command that exits with the codes given, one per run in order (0 once
// they run out), printing the output when it fails; and answers its path.
func healthScript(t *testing.T, output string, codes ...int) string {
	t.Helper()
	dir := t.TempDir()
	var lines strings.Builder
	for _, c := range codes {
		fmt.Fprintln(&lines, c)
	}
	if err := os.WriteFile(filepath.Join(dir, "codes"), []byte(lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
f=%[1]q
code=$(head -n 1 "$f")
tail -n +2 "$f" > "$f.next" && mv "$f.next" "$f"
[ "${code:-0}" = 0 ] && exit 0
echo %[2]q
exit "$code"
`, filepath.Join(dir, "codes"), output)
	path := filepath.Join(dir, "health.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// landingOnParley registers the Parley workspace web with the health
// command and brings item 1 of the member to landing through the scripts
// of an implementer, a gate and a review that pass.
func landingOnParley(t *testing.T, j *joinedTeam, adminKey, volumes, health string) *fakeparley.Hub {
	t.Helper()
	p := fakeparley.New(t)
	p.AddWorkspace(t, "web").Commit(t, gitrepo.DefaultBranch, e2eSpecRoot, "add the spec root")
	p.SetPolicy("web", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true}})
	var w workspaceView
	cliJSON(t, j, adminKey, p.Token()+"\n", &w, "workspaces", "register", "web", "--hub", "parley", "--repo", "web",
		"--hub-url", p.URL(), "--default-branch", "main", "--health", health, "--image", "outpost-test-git")
	if !w.ItemsAllowed {
		t.Fatalf("the workspace takes no items: %s", w.ItemsReason)
	}
	writeScripts(t, volumes, 1, map[string]any{
		agenttest.AfImplFile: []agenttest.AfImpl{{Files: map[string]*string{"greeting.txt": agenttest.Text("hello\n")}, Done: true}},
		agenttest.GateFile:   []agenttest.Gate{{Verdict: "pass"}},
		agenttest.ReviewFile: []agenttest.ReviewAnswer{{Verdict: "agree"}},
	})
	var created itemView
	cliJSON(t, j, j.memberKey, "", &created, "items", "create", "web", "--kind", "change", "--package", "01")
	if created.Number != 1 {
		t.Fatalf("outpost items create answered %+v, want item 1", created)
	}
	return p
}

func TestE2E_LandAndPublish(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	p := landingOnParley(t, j, adminKey, volumes, healthScript(t, "unused"))
	waitItem(t, j, 1, "done")

	versions := itemVersions(t, j, 1)
	last := versions[len(versions)-1]
	lands := p.RequestsTo(fakeparley.RouteLand)
	if len(lands) != 1 || string(lands[0].Body) != fmt.Sprintf(`{"expected_version":%d}`, *last.HubVersion) {
		t.Fatalf("fakeparley's land requests %+v, want one with expected_version %d", lands, *last.HubVersion)
	}
	pushes := p.RequestsTo(fakeparley.RoutePush)
	if len(pushes) != 1 || !strings.HasSuffix(pushes[0].Path, "/workspaces/web/branches/main/push") {
		t.Fatalf("fakeparley's push requests %+v, want one of main", pushes)
	}
	var inbox struct {
		Done []struct {
			ItemNumber int    `json:"item_number"`
			Commit     string `json:"commit"`
		} `json:"done"`
	}
	cliJSON(t, j, j.memberKey, "", &inbox, "inbox")
	if len(inbox.Done) != 1 || inbox.Done[0].ItemNumber != 1 || inbox.Done[0].Commit != p.Repo("web").Head("main") {
		t.Fatalf("the member's done section %+v, want item 1 at main's head", inbox.Done)
	}
}

func TestE2E_RepairAndRevert(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	// The registration's run passes, item 1's landed commit fails, the
	// revert's passes.
	health := healthScript(t, "2 tests failed", 0, 1, 0)
	// The repair item's planner leaves no result: its session fails.
	writeScripts(t, volumes, 2, map[string]any{agenttest.AfSpecFile: agenttest.AfSpec{NoResult: true}})
	landingOnParley(t, j, adminKey, volumes, health)
	var decisions []string
	awaitStored(t, "the repair's session_failed decision", func() bool { decisions = inboxDecisions(t, j); return len(decisions) == 1 })
	var repair itemView
	cliJSON(t, j, j.memberKey, "", &repair, "items", "show", "2")
	if repair.State != "planning" {
		t.Fatalf("the repair item is %s, want planning", repair.State)
	}
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", decisions[0], "abandon"); code != 0 {
		t.Fatalf("outpost decide: exit %d\n%s\n%s", code, stdout, stderr)
	}
	waitItem(t, j, 1, "planning")
	waitItem(t, j, 2, "abandoned")

	var w workspaceView
	awaitStored(t, "the workspace turns green", func() bool {
		cliJSON(t, j, adminKey, "", &w, "workspaces", "show", "web")
		return w.State == "green"
	})
	awaitStored(t, "item 1's plan decision", func() bool { decisions = inboxDecisions(t, j); return len(decisions) == 1 })
	var d struct {
		Kind    string `json:"kind"`
		ItemRef string `json:"item_ref"`
		Body    string `json:"body"`
	}
	cliJSON(t, j, j.memberKey, "", &d, "decisions", "show", decisions[0])
	if d.Kind != "plan" || d.ItemRef != "1" || !strings.Contains(d.Body, "2 tests failed") {
		t.Fatalf("the open decision %+v, want item 1's plan decision holding the health output", d)
	}
}

func TestE2E_HandOver(t *testing.T) {
	root := t.TempDir()
	j, _ := taskServing(t, "OUTPOST_LOCAL_VOLUME_ROOT="+root)
	bID, bKey := joinAnother(t, j, "b")
	cliJSON(t, j, bKey, "credential-b\n", nil, "accounts", "add", "--agent", "claude-code", "--kind", "api_key", "--name", "b's")
	cliJSON(t, j, j.memberKey, "secret-of-a\n", nil, "secrets", "set", "SECRET_A")
	cliJSON(t, j, bKey, "secret-of-b\n", nil, "secrets", "set", "SECRET_B")
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet", "--prompt", "hello")
	waitTask(t, j, j.memberKey, 1, "idle")

	if code, stdout, stderr := runCLI(t, j, j.memberKey, "tasks", "offer", "1", "b"); code != 0 || !strings.Contains(stdout, " sent to b") {
		t.Fatalf("outpost tasks offer: exit %d\n%s\n%s", code, stdout, stderr)
	}
	var inbox struct {
		NeedsYou []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"needs_you"`
	}
	cliJSON(t, j, bKey, "", &inbox, "inbox")
	if len(inbox.NeedsYou) != 1 || inbox.NeedsYou[0].Type != "request" {
		t.Fatalf("b's inbox: %+v", inbox)
	}
	if code, stdout, stderr := runCLI(t, j, bKey, "answer", inbox.NeedsYou[0].ID, "yes"); code != 0 {
		t.Fatalf("outpost answer: exit %d\n%s\n%s", code, stdout, stderr)
	}
	var task struct {
		Owner string `json:"owner"`
	}
	cliJSON(t, j, j.memberKey, "", &task, "tasks", "show", "1")
	if task.Owner != bID {
		t.Fatalf("task 1 is owned by %s after b's yes, want b %s", task.Owner, bID)
	}
	if role := storedQuery(t, j, `SELECT role FROM outpost_task_grants WHERE task_number = 1 AND user_id = ?`, j.memberID); role != "driver" {
		t.Fatalf("the previous owner's grant is %q, want driver", role)
	}

	// The previous owner drives; the turn runs with the owner's secrets.
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "tasks", "send", "1", "more"); code != 0 {
		t.Fatalf("outpost tasks send as the previous owner: exit %d\n%s\n%s", code, stdout, stderr)
	}
	awaitStored(t, "the turn after the hand-over", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE kind = 'agent' AND data LIKE '%echo: more%' LIMIT 1`) != ""
	})
	rec, err := agenttest.ReadRecord(filepath.Join(root, "outpost-task-1", "home"))
	if err != nil || len(rec.Runs) == 0 {
		t.Fatalf("reading the agent's record: %v", err)
	}
	last := rec.Runs[len(rec.Runs)-1]
	if last.Env["SECRET_B"] != "secret-of-b" || last.Env["SECRET_A"] != "" {
		t.Fatalf("the turn after the hand-over ran with SECRET_B %q and SECRET_A %q, want b's alone", last.Env["SECRET_B"], last.Env["SECRET_A"])
	}
}

func TestE2E_Spawn(t *testing.T) {
	port := freePort(t)
	root := t.TempDir()
	j, _ := taskServingOn(t, port, []string{"--session-url", fmt.Sprintf("http://127.0.0.1:%d", port)}, "OUTPOST_LOCAL_VOLUME_ROOT="+root)
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web", "--agent", "claude-code", "--model", "sonnet",
		"--prompt", "tool echo x > x.go && git add x.go && git commit -q -m x && git push -q origin HEAD:outpost/1")
	waitTask(t, j, j.memberKey, 1, "idle")
	out, err := exec.Command("git", "-C", filepath.Join(root, "outpost-task-1", "repo"), "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	pushed := strings.TrimSpace(string(out))

	cliJSON(t, j, j.memberKey, "", nil, "tasks", "send", "1", `mcp spawn_task {"number":1,"brief":"say hi"}`)
	results := func() int {
		n := 0
		for _, e := range taskTranscript(t, j, j.memberKey, 1) {
			if e.Kind == "user" && strings.HasPrefix(fmt.Sprint(e.Data["text"]), "Result of task 2: ") {
				n++
			}
		}
		return n
	}
	awaitStored(t, "task 2's result in task 1", func() bool { return storedState(t, j, 2) == "idle" && results() == 1 })

	var child struct {
		Parent *struct {
			Kind   string `json:"kind"`
			Number int    `json:"number"`
		} `json:"parent"`
		BaseSHA string `json:"base_sha"`
	}
	cliJSON(t, j, j.memberKey, "", &child, "tasks", "show", "2")
	if child.Parent == nil || child.Parent.Kind != "task" || child.Parent.Number != 1 || child.BaseSHA != pushed {
		t.Fatalf("task 2 shows parent %+v and base_sha %q, want task 1 and %s", child.Parent, child.BaseSHA, pushed)
	}

	// A later turn of the child sends nothing more.
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "send", "2", "say again")
	awaitStored(t, "task 2's second turn", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
			WHERE x.number = 2 AND e.kind = 'agent' AND e.data LIKE '%again%' LIMIT 1`) != "" && storedState(t, j, 2) == "idle"
	})
	if n := results(); n != 1 {
		t.Fatalf("task 1 holds %d results of task 2, want 1", n)
	}
}

// parleyItems registers the Parley workspace web, holding the spec root
// and requiring Outpost's checks, and answers its hub.
func parleyItems(t *testing.T, j *joinedTeam, adminKey, health string) *fakeparley.Hub {
	t.Helper()
	p := fakeparley.New(t)
	p.AddWorkspace(t, "web").Commit(t, gitrepo.DefaultBranch, e2eSpecRoot, "add the spec root")
	p.SetPolicy("web", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true}})
	var w workspaceView
	cliJSON(t, j, adminKey, p.Token()+"\n", &w, "workspaces", "register", "web", "--hub", "parley", "--repo", "web",
		"--hub-url", p.URL(), "--default-branch", "main", "--health", health, "--image", "outpost-test-git")
	if !w.ItemsAllowed {
		t.Fatalf("the workspace takes no items: %s", w.ItemsReason)
	}
	return p
}

func TestE2E_RecordRule(t *testing.T) {
	j, adminKey, _ := itemServing(t)
	p := parleyItems(t, j, adminKey, "test -f README.md")
	text := filepath.Join(t.TempDir(), "item.md")
	if err := os.WriteFile(text, []byte("Greet the reader by name.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cliJSON(t, j, j.memberKey, "", nil, "items", "create", "web", "--kind", "feature", "--title", "Greet", "--text-file", text)
	var plan []string
	awaitStored(t, "the plan decision", func() bool { plan = inboxDecisions(t, j); return len(plan) == 1 })

	// The answer, recorded as a decision rule, opens the rule decision.
	code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", plan[0], "revise", "--comment", "keep it small", "--record", "decision")
	if code != 0 || !strings.Contains(stdout, "rule 1: docs/decisions/") {
		t.Fatalf("outpost decide --record: exit %d\n%s\n%s", code, stdout, stderr)
	}
	ruleDecision := storedQuery(t, j, `SELECT decision_id FROM outpost_rules WHERE id = 1`)
	var inbox []string
	awaitStored(t, "the rule decision in the inbox", func() bool {
		inbox = inboxDecisions(t, j)
		return slices.Contains(inbox, ruleDecision)
	})
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", ruleDecision, "approve"); code != 0 {
		t.Fatalf("outpost decide <rule> approve: exit %d\n%s\n%s", code, stdout, stderr)
	}
	awaitStored(t, "rule 1 landed", func() bool {
		return storedQuery(t, j, `SELECT state FROM outpost_rules WHERE id = 1`) == "landed"
	})
	path := storedQuery(t, j, `SELECT path FROM outpost_rules WHERE id = 1`)
	cmd := exec.Command("git", "-C", p.Repo("web").Dir, "show", "main:"+path)
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "Answer: revise") || !strings.Contains(string(out), "keep it small") {
		t.Fatalf("main's %s: %v\n%s", path, err, out)
	}
	if !strings.HasPrefix(path, "docs/decisions/"+time.Now().UTC().Format("2006-01-02")+"-") {
		t.Fatalf("the rule's path is %s", path)
	}
}

func TestE2E_IssueFollows(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	p := parleyItems(t, j, adminKey, "test -f README.md")
	p.AddIssue("web", fakeparley.Issue{Number: 7, Title: "Greet by name", Body: "The greeting names nobody."})
	writeScripts(t, volumes, 1, map[string]any{
		agenttest.AfImplFile: []agenttest.AfImpl{{Files: map[string]*string{"greeting.txt": agenttest.Text("hello\n")}, Done: true}},
		agenttest.GateFile:   []agenttest.Gate{{Verdict: "pass"}},
		agenttest.ReviewFile: []agenttest.ReviewAnswer{{Verdict: "agree"}},
	})
	var created itemView
	cliJSON(t, j, j.memberKey, "", &created, "items", "import", "web", "7", "--kind", "defect")
	var plan []string
	awaitStored(t, "the plan decision", func() bool { plan = inboxDecisions(t, j); return len(plan) == 1 })
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", plan[0], "approve"); code != 0 {
		t.Fatalf("outpost decide: exit %d\n%s\n%s", code, stdout, stderr)
	}
	waitItem(t, j, created.Number, "done")

	change := storedQuery(t, j, `SELECT json_extract(change, '$.number') FROM outpost_items WHERE number = ?`, created.Number)
	sha := p.Repo("web").Head("main")
	var comments, closes []fakeparley.Request
	awaitStored(t, "issue 7 commented on and closed", func() bool {
		comments, closes = p.RequestsTo(fakeparley.RouteCommentIssue), p.RequestsTo(fakeparley.RouteCloseIssue)
		return len(comments) == 1 && len(closes) == 1
	})
	if want := fmt.Sprintf(`{"body":"Outpost item %d plans this: change %s"}`, created.Number, change); string(comments[0].Body) != want ||
		!strings.HasSuffix(comments[0].Path, "/issues/7/comments") {
		t.Fatalf("the plan comment is %s %s, want %s", comments[0].Path, comments[0].Body, want)
	}
	if want := fmt.Sprintf(`{"comment":"Done in change %s, commit %s"}`, change, sha[:7]); string(closes[0].Body) != want ||
		closes[0].Status != http.StatusOK || !strings.HasSuffix(closes[0].Path, "/issues/7/close") {
		t.Fatalf("the close is %s %s (%d), want %s", closes[0].Path, closes[0].Body, closes[0].Status, want)
	}
}

// registerGitLab registers the fake's project grp/app as the workspace gl,
// the weak policy accepted, with the health command.
func registerGitLab(t *testing.T, j *joinedTeam, adminKey string, f *fakegitlab.Hub, health string) workspaceView {
	t.Helper()
	var w workspaceView
	cliJSON(t, j, adminKey, f.Token()+"\n", &w, "workspaces", "register", "gl", "--hub", "gitlab", "--repo", "grp/app",
		"--hub-url", f.APIURL(), "--default-branch", "main", "--health", health, "--image", "outpost-test-git", "--accept-weak-policy")
	if w.State != "green" || !w.ItemsAllowed || w.Guarantee != "people with admin rights can bypass it" {
		t.Fatalf("the GitLab workspace answered %+v, want green with items allowed", w)
	}
	return w
}

func TestE2E_GitLabTask(t *testing.T) {
	f := fakegitlab.New(t)
	repo := f.AddProject(t, "grp/app")
	port := freePort(t)
	j, _ := taskServingOn(t, port, []string{"--session-url", fmt.Sprintf("http://127.0.0.1:%d", port)},
		"OUTPOST_LOCAL_VOLUME_ROOT="+t.TempDir(), "OUTPOST_CI_POLL_EVERY=50ms", "OUTPOST_SLEEP_CHECK_EVERY=50ms", "OUTPOST_IDLE_SCALE=0.001")
	_, adminKey := signIn(t, j, "admin", e2eAdminEmail)
	registerGitLab(t, j, adminKey, f, "true")

	// The agent commits and pushes its branch with the project's token, as
	// a git credential of its own would; in full mode, since auto mode
	// holds a push for a reviewer the workspace does not name.
	auth := base64.StdEncoding.EncodeToString([]byte("oauth2:" + f.Token()))
	push := "GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.com GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@example.com " +
		"git commit -q --allow-empty -m work && git config http.extraHeader 'Authorization: Basic " + auth + "' && git push -q origin outpost/1"
	prompt, _ := json.Marshal(map[string]string{"command": push})
	cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "gl", "--agent", "claude-code", "--model", "sonnet",
		"--mode", "full", "--prompt", "tool Bash "+string(prompt))
	var sha string
	awaitStored(t, "outpost/1 on the fake", func() bool {
		cmd := exec.Command("git", "-C", repo.Dir, "rev-parse", "--verify", "-q", "refs/heads/outpost/1")
		cmd.Env = gitrepo.Env()
		out, err := cmd.Output()
		sha = strings.TrimSpace(string(out))
		return err == nil && sha != ""
	})
	if headMessage(t, repo, "outpost/1") != "work" {
		t.Fatalf("outpost/1's head is %q, want the agent's commit", headMessage(t, repo, "outpost/1"))
	}
	waitTask(t, j, j.memberKey, 1, "idle")

	cliJSON(t, j, j.memberKey, "", nil, "tasks", "send", "1", `mcp wait_for_ci {"number":1,"ref":"outpost/1"}`)
	awaitStored(t, "the wait", func() bool {
		return storedQuery(t, j, `SELECT state FROM outpost_ci_waits WHERE task_number = 1 AND sha = ?`, sha) == "waiting"
	})
	f.AddStatus("grp/app", sha, fakegitlab.Status{Name: "test", Status: "success"})
	want := "CI for outpost/1 at " + sha[:7] + ": passed"
	awaitStored(t, "the CI result delivered", func() bool {
		return storedQuery(t, j, `SELECT data FROM outpost_transcript WHERE task_id = (SELECT id FROM outpost_tasks WHERE number = 1)
			AND kind = 'user' AND data LIKE ? LIMIT 1`, "%"+want+"%") != ""
	})
	if got := storedQuery(t, j, `SELECT state FROM outpost_ci_waits WHERE task_number = 1 AND sha = ?`, sha); got != "passed" {
		t.Fatalf("the wait is %q, want passed", got)
	}
	for _, r := range f.Requests() {
		if r.Route != fakegitlab.RouteGit && r.Header.Get("Private-Token") != f.Token() {
			t.Fatalf("an API call without the token: %s %s", r.Method, r.Path)
		}
	}
}

func TestE2E_GitLabItem(t *testing.T) {
	j, adminKey, volumes := itemServing(t)
	f := fakegitlab.New(t)
	f.AddProject(t, "grp/app").Commit(t, gitrepo.DefaultBranch, e2eSpecRoot, "add the spec root")
	f.AddIssue("grp/app", fakegitlab.Issue{IID: 7, Title: "Greet by name", Description: "The greeting names nobody."})
	registerGitLab(t, j, adminKey, f, healthScript(t, "unused"))
	writeScripts(t, volumes, 1, map[string]any{
		agenttest.AfImplFile: []agenttest.AfImpl{{Files: map[string]*string{"greeting.txt": agenttest.Text("hello\n")}, Done: true}},
		agenttest.GateFile:   []agenttest.Gate{{Verdict: "pass"}},
		agenttest.ReviewFile: []agenttest.ReviewAnswer{{Verdict: "agree"}},
	})
	var created itemView
	cliJSON(t, j, j.memberKey, "", &created, "items", "import", "gl", "7", "--kind", "defect")
	var plan []string
	awaitStored(t, "the plan decision", func() bool { plan = inboxDecisions(t, j); return len(plan) == 1 })
	if code, stdout, stderr := runCLI(t, j, j.memberKey, "decide", plan[0], "approve"); code != 0 {
		t.Fatalf("outpost decide: exit %d\n%s\n%s", code, stdout, stderr)
	}
	waitItem(t, j, created.Number, "done")

	versions := itemVersions(t, j, created.Number)
	sha := versions[len(versions)-1].SHA
	var got []string
	for _, s := range f.Statuses("grp/app", sha) {
		if s.Status == "success" {
			got = append(got, s.Name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"outpost-gate", "outpost-release", "outpost-review"}) {
		t.Fatalf("the passed version %s has the successful statuses %v, want Outpost's three", sha, got)
	}
	merges := f.RequestsTo(fakegitlab.RouteMergeMR)
	if len(merges) != 1 || merges[0].Status != http.StatusOK || !strings.Contains(string(merges[0].Body), `"sha":"`+sha+`"`) {
		t.Fatalf("fakegitlab's merges %+v, want one at %s", merges, sha)
	}
	mrs := f.MergeRequests("grp/app")
	if len(mrs) != 1 || mrs[0].State != "merged" || strings.HasPrefix(mrs[0].Title, "Draft: ") {
		t.Fatalf("the merge requests %+v, want one merged and ready", mrs)
	}
	var issue fakegitlab.Issue
	awaitStored(t, "issue 7 closed", func() bool { issue, _ = f.Issue("grp/app", 7); return issue.State == "closed" })
	change := strconv.Itoa(mrs[0].IID)
	want := []string{
		fmt.Sprintf("Outpost item %d plans this: change %s", created.Number, change),
		fmt.Sprintf("Done in change %s, commit %s", change, mrs[0].MergeCommitSHA[:7]),
	}
	if !slices.Equal(issue.Notes, want) {
		t.Fatalf("issue 7's notes %q, want %q", issue.Notes, want)
	}
}
