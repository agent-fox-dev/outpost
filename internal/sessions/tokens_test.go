package sessions_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/sessions"
)

// mcpConfig is the --mcp-config of a claude run.
type mcpConfig struct {
	MCPServers map[string]struct {
		Type          string `json:"type"`
		URL           string `json:"url"`
		HeadersHelper string `json:"headersHelper"`
	} `json:"mcpServers"`
}

// runsOf reads the fake agent's runs of task n.
func runsOf(t testing.TB, s *servertest.Sessions, n int64, agent string) []agenttest.RecordedRun {
	t.Helper()
	rec, err := agenttest.ReadRecord(homeOf(t, s, n))
	if err != nil {
		t.Fatalf("reading task %d's record: %v", n, err)
	}
	var out []agenttest.RecordedRun
	for _, r := range rec.Runs {
		if r.Agent == agent {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		t.Fatalf("task %d ran no %s", n, agent)
	}
	return out
}

// argAfter is the value after the flag in args, "" without it.
func argAfter(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// runHelper runs the headers helper as an executable with HOME set.
func runHelper(t testing.TB, path, home string) map[string]string {
	t.Helper()
	cmd := exec.Command(path)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("running %s: %v", path, err)
	}
	var h map[string]string
	if err := json.Unmarshal(out, &h); err != nil {
		t.Fatalf("%s printed %q: %v", path, out, err)
	}
	return h
}

func TestSessionToken_Issued(t *testing.T) {
	s := servertest.NewSessions(t)
	before := time.Now()
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	home := homeOf(t, s, n)
	tok := tokenOf(t, s, n)

	info, err := apikit.ValidateCredential(ctx, s.DB(), tok)
	if err != nil {
		t.Fatalf("apikit refuses the session token: %v", err)
	}
	perms := slices.Sorted(slices.Values(info.Permissions))
	if info.CredentialType != "pat" || info.UserID != s.A.ID || !slices.Equal(perms, []string{"tasks:drive", "tasks:read", "team:read"}) {
		t.Fatalf("the token is %s of %s with %v; want a PAT of A with tasks:drive, tasks:read, team:read", info.CredentialType, info.UserID, perms)
	}
	var name, expires string
	var days int
	if err := s.DB().SqlDB.QueryRow(`SELECT name, expires_days, expires_at FROM pats WHERE token_id = ?`, tokenID(tok)).
		Scan(&name, &days, &expires); err != nil {
		t.Fatal(err)
	}
	exp, err := time.Parse(apikitTime, expires)
	if err != nil {
		t.Fatalf("expires_at %q: %v", expires, err)
	}
	if want := before.Add(24 * time.Hour); name != fmt.Sprintf("session task %d", n) || days != 1 ||
		exp.Before(want.Add(-time.Minute)) || exp.After(want.Add(time.Minute)) {
		t.Fatalf("pats row %q, %d days, expires %v; want \"session task %d\", 1 and about %v", name, days, exp, n, want)
	}
	var task int64
	if err := s.DB().SqlDB.QueryRow(`SELECT task_number FROM outpost_session_tokens WHERE token_id = ?`, tokenID(tok)).Scan(&task); err != nil || task != n {
		t.Fatalf("outpost_session_tokens: task %d (%v), want %d", task, err, n)
	}

	// The helper: mode 0700, reading the token file each time.
	helper := filepath.Join(home, ".outpost", "headers.sh")
	fi, err := os.Stat(helper)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("headers.sh: %v, mode %v; want 0700", err, fi.Mode().Perm())
	}
	body, _ := os.ReadFile(helper)
	if !strings.Contains(string(body), `"$HOME/.outpost/token"`) {
		t.Fatalf("headers.sh does not read \"$HOME/.outpost/token\":\n%s", body)
	}
	if h := runHelper(t, helper, home); h["Authorization"] != "Bearer "+tok {
		t.Fatalf("headers.sh printed %v", h)
	}

	// Claude Code: --mcp-config naming the session URL and the helper.
	run := runsOf(t, s, n, "claude")[0]
	var cfg mcpConfig
	if err := json.Unmarshal([]byte(argAfter(run.Args, "--mcp-config")), &cfg); err != nil {
		t.Fatalf("claude ran without a --mcp-config (%v): %v", err, run.Args)
	}
	o, ok := cfg.MCPServers["outpost"]
	if !ok || o.Type != "http" || o.URL != s.Server.Server().SessionURL()+"/api/v1/mcp" {
		t.Fatalf("--mcp-config %+v, want outpost of type http at %s/api/v1/mcp", cfg, s.Server.Server().SessionURL())
	}
	if h := runHelper(t, o.HeadersHelper, home); h["Authorization"] != "Bearer "+tok {
		t.Fatalf("the configured headersHelper printed %v", h)
	}

	// Codex: config.toml and OUTPOST_TOKEN read from the file each turn.
	s.ConnectAccount(t, s.A.Key, "codex", "api_key", "cx")
	r := s.Do(t, http.MethodPost, "/api/v1/tasks", s.A.Key, map[string]any{
		"workspace": "app", "agent": "codex", "model": "gpt-5", "prompt": "say 1"})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a codex task: status %d: %s", r.Status, r.Body)
	}
	var created struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &created)
	cx := created.Number
	s.WaitState(t, cx, "idle")
	cxTok := tokenOf(t, s, cx)
	conf, err := os.ReadFile(filepath.Join(homeOf(t, s, cx), ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[mcp_servers.outpost]", fmt.Sprintf("url = %q", s.Server.Server().SessionURL()+"/api/v1/mcp"),
		`bearer_token_env_var = "OUTPOST_TOKEN"`} {
		if !strings.Contains(string(conf), want) {
			t.Fatalf("config.toml lacks %s:\n%s", want, conf)
		}
	}
	if got := runsOf(t, s, cx, "codex")[0].Env["OUTPOST_TOKEN"]; got != cxTok {
		t.Fatalf("the codex turn's OUTPOST_TOKEN is %q, want the token file's", got)
	}
}

func TestSessionToken_ResumedWithTheSameConfig(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	// Not http://outpost.test: the local engine rewrites "/outpost" in
	// every argument to the volume's directory.
	fixed := servertest.WithOptions(func(o *server.Options) { o.SessionURL = "http://sessions.test:1" })
	s := servertest.NewSessions(t, servertest.WithDirs(configDir, dataDir), fixed)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	first := argAfter(runsOf(t, s, n, "claude")[0].Args, "--mcp-config")
	if !strings.Contains(first, "http://sessions.test:1/api/v1/mcp") {
		t.Fatalf("--mcp-config %q does not name the session URL", first)
	}
	s.Shutdown()

	again := &servertest.Sessions{Local: s.Local, Workspace: s.Workspace, A: s.A}
	again.Server = servertest.New(t, servertest.WithDirs(configDir, dataDir), servertest.WithEngine(s.Local), fixed)
	again.SendMessage(t, s.A.Key, n, "say 1", "")
	waitFor(t, "the agent resumed", 20*time.Second, func() bool {
		runs := runsOf(t, again, n, "claude")
		return len(runs) >= 2 && argAfter(runs[len(runs)-1].Args, "--resume") != ""
	})
	runs := runsOf(t, again, n, "claude")
	if got := argAfter(runs[len(runs)-1].Args, "--mcp-config"); got != first {
		t.Fatalf("the resumed run's --mcp-config %q, want %q", got, first)
	}
	again.WaitState(t, n, "idle")
}

func TestSessionToken_RevokedWhenTheSessionEnds(t *testing.T) {
	s := servertest.NewSessions(t)
	unauthorized := func(tok string, n int64) {
		t.Helper()
		if !revokedAt(t, s.Server, tok).Valid {
			t.Fatalf("task %d's token is not revoked", n)
		}
		if got := status(t, s.Server, tok, fmt.Sprintf("/api/v1/tasks/%d", n)); got != http.StatusUnauthorized {
			t.Fatalf("task %d's revoked token: status %d, want 401", n, got)
		}
	}
	archive := func(n int64) {
		t.Helper()
		if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", n), s.A.Key, nil); r.Status/100 != 2 {
			t.Fatalf("archiving task %d: status %d: %s", n, r.Status, r.Body)
		}
	}

	t.Run("archive", func(t *testing.T) {
		n := s.CreateTask(t, s.A.Key, "say 1")
		s.WaitState(t, n, "idle")
		tok := tokenOf(t, s, n)
		archive(n)
		unauthorized(tok, n)
	})

	t.Run("a failed restart, then retry", func(t *testing.T) {
		n := s.CreateTask(t, s.A.Key, "say 1")
		s.WaitState(t, n, "idle")
		tok := tokenOf(t, s, n)
		var container string
		if err := s.DB().SqlDB.QueryRow(`SELECT container_id FROM outpost_tasks WHERE number = ?`, n).Scan(&container); err != nil {
			t.Fatal(err)
		}
		s.Local.FailStart("no room for the container")
		if err := s.Local.Remove(ctx, container); err != nil {
			t.Fatal(err)
		}
		s.SendMessage(t, s.A.Key, n, "say 1", "")
		s.WaitState(t, n, "failed")
		unauthorized(tok, n)

		s.Local.FailStart("")
		if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/retry", n), s.A.Key, nil); r.Status/100 != 2 {
			t.Fatalf("retrying task %d: status %d: %s", n, r.Status, r.Body)
		}
		s.WaitState(t, n, "idle")
		fresh := tokenOf(t, s, n)
		if fresh == tok {
			t.Fatal("the retried session has the failed session's token")
		}
		if got := status(t, s.Server, fresh, fmt.Sprintf("/api/v1/tasks/%d", n)); got != http.StatusOK {
			t.Fatalf("the retried session's token: status %d, want 200", got)
		}
		unauthorized(tok, n)
	})

	t.Run("renewed, then archived", func(t *testing.T) {
		n := s.CreateTask(t, s.A.Key, "say 1")
		s.WaitState(t, n, "idle")
		t1 := tokenOf(t, s, n)
		expireAt(t, s.Server, t1, time.Now().Add(time.Hour))
		if err := sessions.Renew(ctx, s.DB(), s.Local, time.Now()); err != nil {
			t.Fatal(err)
		}
		t2 := tokenOf(t, s, n)
		if t2 == t1 {
			t.Fatal("no new token after the renewal")
		}
		archive(n)
		unauthorized(t1, n)
		unauthorized(t2, n)
	})
}

// A failed start revokes the session's tokens before the task shows
// failed: the trigger counts, in the transaction that makes the task
// failed, the tokens of its session that still work.
func TestSessionToken_RevokedBeforeAFailedStartShowsFailed(t *testing.T) {
	s := servertest.NewSessions(t)
	db := s.DB().SqlDB
	for _, q := range []string{
		`CREATE TABLE live_when_failed (task_number INTEGER, live INTEGER)`,
		`CREATE TRIGGER live_when_failed AFTER UPDATE OF state ON outpost_tasks
		 WHEN NEW.state = 'failed' AND OLD.state <> 'failed'
		 BEGIN
		   INSERT INTO live_when_failed (task_number, live) VALUES (NEW.number,
		     (SELECT COUNT(*) FROM pats WHERE revoked_at IS NULL AND token_id IN
		       (SELECT token_id FROM outpost_session_tokens WHERE task_number = NEW.number)));
		 END`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	var container string
	if err := db.QueryRow(`SELECT container_id FROM outpost_tasks WHERE number = ?`, n).Scan(&container); err != nil {
		t.Fatal(err)
	}
	s.Local.FailStart("no room for the container")
	t.Cleanup(func() { s.Local.FailStart("") })
	if err := s.Local.Remove(ctx, container); err != nil {
		t.Fatal(err)
	}
	s.SendMessage(t, s.A.Key, n, "say 1", "")
	s.WaitState(t, n, "failed")

	var live int
	if err := db.QueryRow(`SELECT live FROM live_when_failed WHERE task_number = ?`, n).Scan(&live); err != nil {
		t.Fatalf("reading the tokens live when task %d became failed: %v", n, err)
	}
	if live != 0 {
		t.Fatalf("task %d became failed with %d of its session's tokens still working", n, live)
	}
}
