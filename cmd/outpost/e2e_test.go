package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/testutil"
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
	j := &joinedTeam{d: newInstallDirs(t), oauth: testutil.NewFakeOAuth(t)}
	writeConfig(t, j.d, fmt.Sprintf(`[server]
port = 0
bind = "127.0.0.1"
external_url = "http://outpost.test"

[[oauth.providers]]
name = "github"
client_id = "outpost-e2e"
client_secret = "outpost-e2e-secret"
authorize_url = %q
token_url = %q
userinfo_url = %q
`, j.oauth.AuthorizeURL(), j.oauth.TokenURL(), j.oauth.UserinfoURL()))
	j.s = startServe(t, j.d, []string{"--admin-email", e2eAdminEmail})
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
