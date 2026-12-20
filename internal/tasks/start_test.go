package tasks_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/secrets"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

func TestStartSession_ContainerAndBranch(t *testing.T) {
	t.Parallel()
	limits := servertest.WithOptions(func(o *server.Options) { o.TaskCPUs, o.TaskMemoryMB = 1.5, 2048 })
	files := scripts("true\n", "true\n")

	cases := []struct {
		name   string
		parley bool
	}{
		{"git", false},
		{"parley", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, limits)
			var repo *gitrepo.Repo
			var p *fakeparley.Hub
			if tc.parley {
				p = fakeparley.New(t)
				repo = f.parleyWorkspace(t, p, "web", files)
			} else {
				repo = f.gitWorkspace(t, "web", files)
			}
			v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
			n := v.Number
			f.waitState(t, n, "idle")

			cs := f.containersOf(n)
			if len(cs) != 1 {
				t.Fatalf("%d containers named %s, want one", len(cs), containerName(n))
			}
			c := cs[0]
			if c.Image != imageOf("web") || !maps.Equal(c.Volumes, map[string]string{containerName(n): "/outpost"}) ||
				c.CPUs != 1.5 || c.MemoryMB != 2048 {
				t.Fatalf("container %+v, want image %s, only its volume at /outpost, 1.5 CPUs and 2048 MB", c, imageOf("web"))
			}
			if id := f.stored(t, n, "container_id"); id != c.ID {
				t.Fatalf("container_id %q, want %q", id, c.ID)
			}
			if b := f.git(t, n, "rev-parse", "--abbrev-ref", "HEAD"); b != fmt.Sprintf("outpost/%d", n) {
				t.Fatalf("the repository is on %q, want outpost/%d", b, n)
			}
			if head := f.git(t, n, "rev-parse", "HEAD"); head != repo.Head("main") {
				t.Fatalf("the branch is at %s, want main's head %s", head, repo.Head("main"))
			}

			execs := f.execsOf(n)
			if len(execs) == 0 {
				t.Fatal("no exec ran")
			}
			for _, e := range execs[1:] {
				if e.User != agentUser || e.Env["HOME"] != homeDir {
					t.Errorf("exec %q runs as %q with HOME %q, want %s and %s", e.Cmd, e.User, e.Env["HOME"], agentUser, homeDir)
				}
			}
			runs := append(f.scriptExecs(n, setupPath), f.scriptExecs(n, resumePath)...)
			runs = append(runs, f.agentExecs(n)...)
			if len(runs) != 3 {
				t.Fatalf("%d script and agent execs, want setup, resume and the agent", len(runs))
			}
			for _, e := range runs {
				if e.Workdir != repoDir {
					t.Errorf("exec %q runs in %q, want %s", e.Cmd, e.Workdir, repoDir)
				}
			}

			if tc.parley {
				forks := p.RequestsTo(fakeparley.RouteForks)
				if len(forks) != 1 || forks[0].Path != "/api/v1/workspaces/web/forks" ||
					!strings.Contains(string(forks[0].Body), fmt.Sprintf(`"name":"t%d"`, n)) {
					t.Fatalf("fork requests %+v, want one POST of the name t%d", forks, n)
				}
				fork := fmt.Sprintf("/git/%s/web--t%d.git/", fakeparley.DefaultOrg, n)
				cloned := false
				for _, r := range p.RequestsTo(fakeparley.RouteGit) {
					cloned = cloned || strings.HasPrefix(r.Path, fork)
				}
				if !cloned {
					t.Fatalf("no clone from the fork's URL %s", fork)
				}
			}
		})
	}

	t.Run("default limits", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.gitWorkspace(t, "web", nil)
		v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
		f.waitState(t, v.Number, "idle")
		cs := f.containersOf(v.Number)
		if len(cs) != 1 || cs[0].CPUs != 2 || cs[0].MemoryMB != 4096 {
			t.Fatalf("containers %+v, want one with 2 CPUs and 4096 MB", cs)
		}
	})
}

// reserved are the names of the variables Outpost sets.
var reserved = []string{"HOME", "PATH", "OUTPOST_X", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY"}

// proxyEnv is the egress proxy's variables of task n's agent: the URL
// with the task's own credentials.
func proxyEnv(t interface{ Fatal(...any) }, s *servertest.Server, n int64) map[string]string {
	var secret string
	if err := s.DB().SqlDB.QueryRow(`SELECT proxy_secret FROM outpost_tasks WHERE number = ?`, n).Scan(&secret); err != nil {
		t.Fatal(err)
	}
	session, _ := url.Parse(s.Server().SessionURL())
	_, port, _ := net.SplitHostPort(s.Server().EgressAddr())
	proxy := fmt.Sprintf("http://t%d:%s@%s", n, secret, net.JoinHostPort(session.Hostname(), port))
	return map[string]string{"HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "http_proxy": proxy, "https_proxy": proxy}
}

// proxyNames are the eleven variables of the egress proxy and its CA.
var proxyNames = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"}

// outpostEnv is the eleven variables of task n's session: the proxy URL
// with the task's own credentials, and the CA files.
func outpostEnv(t interface{ Fatal(...any) }, s *servertest.Server, n int64) map[string]string {
	env := proxyEnv(t, s, n)
	env["NO_PROXY"], env["no_proxy"] = "localhost,127.0.0.1", "localhost,127.0.0.1"
	env["NODE_EXTRA_CA_CERTS"] = homeDir + "/.outpost/ca.pem"
	for _, k := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		env[k] = homeDir + "/.outpost/ca-bundle.pem"
	}
	return env
}

// agentRuns is every exec of task n that ran the agent's CLI, codex's
// through the shell that reads its session token first.
func (f *fixture) agentRuns(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if len(e.Cmd) > 0 && (e.Cmd[0] == "claude" || e.Cmd[0] == "codex") || len(e.Cmd) > 2 && strings.Contains(e.Cmd[2], "exec codex") {
			out = append(out, e)
		}
	}
	return out
}

// holds fails the test unless env holds every variable of want with its
// value.
func holds(t interface{ Fatalf(string, ...any) }, what string, env, want map[string]string) {
	for k, v := range want {
		if env[k] != v {
			t.Fatalf("%s's %s is %q, want %q", what, k, env[k], v)
		}
	}
}

func TestStartSession_Isolation(t *testing.T) {
	fewChecks(t, 3)
	f := newFixture(t)
	files := scripts("", "true\n")
	f.gitWorkspace(t, "one", files)
	f.gitWorkspace(t, "two", files)
	var wsIDs []string
	for _, name := range []string{"one", "two"} {
		var id string
		if err := f.s.DB().SqlDB.QueryRow(`SELECT id FROM outpost_workspaces WHERE name = ?`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		wsIDs = append(wsIDs, id)
	}
	type member struct{ id, key string }
	members := []member{{f.memberID, f.memberKey}}
	for _, login := range []string{"noor", "ola"} {
		id, key := f.s.MakeMember(t, login)
		f.s.ConnectAccount(t, key, "claude-code", "api_key", "acct-"+login)
		members = append(members, member{id, key})
	}
	credentialOf := map[string]string{
		members[0].id: servertest.AccountCredential("mine"),
		members[1].id: servertest.AccountCredential("acct-noor"),
		members[2].id: servertest.AccountCredential("acct-ola"),
	}
	pool := []string{"GH_TOKEN", "NPM_TOKEN", "AWS_KEY", "A"}
	var seq int

	rapid.Check(t, func(rt *rapid.T) {
		if _, err := f.s.DB().SqlDB.Exec(`DELETE FROM outpost_secrets`); err != nil {
			rt.Fatal(err)
		}
		active := members[:rapid.IntRange(2, 3).Draw(rt, "members")]
		var personal []string
		for _, m := range active {
			for _, name := range rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 0, 3, rapid.ID[string]).Draw(rt, "secrets of "+m.id) {
				seq++
				value := fmt.Sprintf("personal-%d-%s", seq, name)
				f.sealSecret(rt, "member", m.id, name, value, nil)
				personal = append(personal, value)
			}
		}
		for _, name := range rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 0, 3, rapid.ID[string]).Draw(rt, "team secrets") {
			scoped := rapid.SliceOfNDistinct(rapid.SampledFrom(wsIDs), 0, 2, rapid.ID[string]).Draw(rt, "workspaces of "+name)
			seq++
			f.sealSecret(rt, "team", "", name, fmt.Sprintf("team-%d-%s", seq, name), scoped)
		}

		type started struct {
			n           int64
			owner, wsID string
		}
		var tasks []started
		for i := range rapid.IntRange(2, 5).Draw(rt, "tasks") {
			m := rapid.SampledFrom(active).Draw(rt, fmt.Sprintf("owner of task %d", i))
			w := rapid.IntRange(0, 1).Draw(rt, fmt.Sprintf("workspace of task %d", i))
			v := f.create(t, m.key, taskBody([]string{"one", "two"}[w], "hi", nil))
			tasks = append(tasks, started{v.Number, m.id, wsIDs[w]})
		}
		for _, task := range tasks {
			f.waitState(t, task.n, "idle")
			n := task.n
			for _, c := range f.containersOf(n) {
				if !maps.Equal(c.Volumes, map[string]string{containerName(n): "/outpost"}) {
					rt.Fatalf("task %d's container mounts %v, want only its own volume", n, c.Volumes)
				}
			}
			given, err := secrets.ForSession(bg(), f.s.DB().SqlDB, f.s.Vault(), task.owner, task.wsID)
			if err != nil {
				rt.Fatal(err)
			}
			resume := f.scriptExecs(n, resumePath)
			agents := f.agentExecs(n)
			if len(resume) != 1 || len(agents) != 1 {
				rt.Fatalf("task %d: %d resume and %d agent execs, want one each", n, len(resume), len(agents))
			}
			wantResume := maps.Clone(given)
			if _, ok := wantResume["GH_TOKEN"]; ok {
				// A provider secret is given as its placeholder.
				wantResume["GH_TOKEN"] = "outpost:credential:GH_TOKEN"
			}
			wantResume["HOME"], wantResume["PATH"] = homeDir, agent.Path
			maps.Copy(wantResume, outpostEnv(rt, f.s, n))
			if !maps.Equal(resume[0].Env, wantResume) {
				rt.Fatalf("task %d: resume's environment %v, want %v", n, resume[0].Env, wantResume)
			}
			wantAgent := maps.Clone(wantResume)
			wantAgent["ANTHROPIC_API_KEY"] = "outpost:credential:ANTHROPIC_API_KEY"
			if got, _ := f.s.Tasks().Credential(bg(), n, "ANTHROPIC_API_KEY"); got != credentialOf[task.owner] {
				rt.Fatalf("task %d's ANTHROPIC_API_KEY is answered with %q, want its owner's credential", n, got)
			}
			// The guard's settings, and git's hooks pinned to its own.
			maps.Copy(wantAgent, map[string]string{
				"OUTPOST_SESSION_URL": f.s.Server().SessionURL(), "OUTPOST_TASK": fmt.Sprint(n),
				"OUTPOST_GUARD_RETRY_WINDOW": "1m0s", "OUTPOST_GUARD_RETRY_EVERY": "5s", "OUTPOST_GUARD_POLL_WAIT": "1m0s",
				"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.hooksPath", "GIT_CONFIG_VALUE_0": "/outpost/home/.outpost/hooks",
				"NO_PROXY": "localhost,127.0.0.1", "no_proxy": "localhost,127.0.0.1",
			})
			maps.Copy(wantAgent, proxyEnv(rt, f.s, n))
			if !maps.Equal(agents[0].Env, wantAgent) {
				rt.Fatalf("task %d: the agent's environment %v, want %v", n, agents[0].Env, wantAgent)
			}
			for _, value := range personal {
				if slices.Contains(slices.Collect(maps.Values(agents[0].Env)), value) && !slices.Contains(slices.Collect(maps.Values(given)), value) {
					rt.Fatalf("task %d's agent holds another member's personal value %q", n, value)
				}
			}
		}
	})

	t.Run("the proxy and the CA", func(t *testing.T) {
		f.s.ConnectAccount(t, f.memberKey, "codex", "api_key", "mine-codex")
		f.gitWorkspace(t, "svc", map[string]string{
			setupPath:    `env > "$HOME/setup.env"` + "\n",
			resumePath:   `env > "$HOME/resume.env"` + "\n",
			servicesPath: "services:\n  - name: idle\n    command: sleep 600\n",
		})
		for _, tc := range []struct{ agent, model string }{{"claude-code", "sonnet"}, {"codex", "gpt-5"}} {
			t.Run(tc.agent, func(t *testing.T) {
				n := f.create(t, f.memberKey, taskBody("svc", "hi", map[string]any{"agent": tc.agent, "model": tc.model})).Number
				f.waitState(t, n, "idle")
				if conn, status, msg := f.dialTerminal(t, f.openTerminal(t, n).URL, 70*time.Second); conn == nil {
					t.Fatalf("dialing the terminal: status %d %q", status, msg)
				}
				want := outpostEnv(t, f.s, n)
				for what, execs := range map[string][]enginetest.ExecRecord{
					"resume": f.scriptExecs(n, resumePath), "the service": f.serviceExecs(n, "idle"), "the terminal": f.terminalExecs(n),
					"the agent": f.agentRuns(n),
				} {
					if len(execs) == 0 {
						t.Fatalf("no exec of %s", what)
					}
					holds(t, what, execs[0].Env, want)
				}
				// The agent's process sees the volume where the container
				// mounts it.
				vol := f.eng.VolumeDir(containerName(n))
				record, err := agenttest.ReadRecord(filepath.Join(vol, "home"))
				if err != nil || len(record.Runs) == 0 {
					t.Fatalf("the fake agent's record: %v", err)
				}
				seen := map[string]string{}
				for k, v := range want {
					seen[k] = strings.Replace(v, "/outpost", vol, 1)
				}
				holds(t, "the agent's process", record.Runs[len(record.Runs)-1].Env, seen)

				for what, execs := range map[string][]enginetest.ExecRecord{"setup": f.scriptExecs(n, setupPath), "the clone": f.cloneExecs(n)} {
					if len(execs) == 0 {
						t.Fatalf("no exec of %s", what)
					}
					for _, name := range proxyNames {
						if _, ok := execs[0].Env[name]; ok {
							t.Fatalf("%s was given %s", what, name)
						}
					}
				}
				setupEnv, err := os.ReadFile(filepath.Join(vol, "home", "setup.env"))
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range proxyNames {
					if strings.Contains("\n"+string(setupEnv), "\n"+name+"=") {
						t.Fatalf("setup's environment holds %s", name)
					}
				}
			})
		}
	})

	t.Run("reserved names", func(t *testing.T) {
		if _, err := f.s.DB().SqlDB.Exec(`DELETE FROM outpost_secrets`); err != nil {
			t.Fatal(err)
		}
		for _, name := range reserved {
			f.sealSecret(t, "team", "", name, "team-"+name, nil)
			f.sealSecret(t, "member", f.memberID, name, "own-"+name, nil)
		}
		for _, name := range proxyNames {
			f.sealSecret(t, "member", f.memberID, name, "own-"+name, nil)
		}
		v := f.create(t, f.memberKey, taskBody("one", "hi", nil))
		f.waitState(t, v.Number, "idle")
		agents := f.agentExecs(v.Number)
		if len(agents) != 1 {
			t.Fatalf("%d agent execs, want one", len(agents))
		}
		env := agents[0].Env
		if env["HOME"] != homeDir || env["PATH"] != agent.Path || env["ANTHROPIC_API_KEY"] != "outpost:credential:ANTHROPIC_API_KEY" {
			t.Fatalf("the agent's HOME %q, PATH %q, ANTHROPIC_API_KEY %q: a secret won over Outpost's own", env["HOME"], env["PATH"], env["ANTHROPIC_API_KEY"])
		}
		for _, name := range []string{"OUTPOST_X", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY"} {
			if _, ok := env[name]; ok {
				t.Errorf("the agent was given the secret %s", name)
			}
		}
		notices := map[string]bool{}
		for _, e := range ofKind(f.transcript(t, f.memberKey, v.Number), "notice") {
			notices[e.Data["text"].(string)] = true
		}
		for _, name := range append(slices.Clone(reserved), proxyNames...) {
			if text := "secret " + name + " is named like a variable Outpost sets; not given"; !notices[text] {
				t.Errorf("no notice %q", text)
			}
		}
		want := outpostEnv(t, f.s, v.Number)
		holds(t, "the agent", env, want)
		for _, e := range f.scriptExecs(v.Number, resumePath) {
			holds(t, "resume", e.Env, want)
		}
		for _, e := range f.scriptExecs(v.Number, resumePath) {
			for _, name := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY"} {
				if _, ok := e.Env[name]; ok {
					t.Errorf("resume was given %s", name)
				}
			}
		}
	})
}

// codexTask creates a codex task of the member on a ChatGPT login of the
// auth.json given, and answers its number and the login's tokens.
func (f *fixture) codexTask(t *testing.T, auth string, extra map[string]any) (int64, accounts.Tokens) {
	t.Helper()
	f.s.ConnectAccountCredential(t, f.memberKey, "codex", "subscription", "login", auth)
	login, _ := accounts.ParseAuthJSON([]byte(auth))
	body := map[string]any{"workspace": "web", "agent": "codex", "model": "gpt-5-codex", "prompt": "hello"}
	maps.Copy(body, extra)
	return f.create(t, f.memberKey, body).Number, login
}

// jwtPart decodes the part of a JWT.
func jwtPart(t *testing.T, part string) map[string]any {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Fatalf("the JWT part %q: %v", part, err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("the JWT part %s: %v", b, err)
	}
	return m
}

func TestStartSession_CodexLogin(t *testing.T) {
	t.Parallel()
	clock := servertest.NewClock()
	f := newFixture(t, servertest.WithClock(clock))
	f.gitWorkspace(t, "web", nil)
	n, login := f.codexTask(t, servertest.CodexAuthJSON(t, clock.Now().Add(2*time.Hour)), nil)
	f.waitState(t, n, "idle")

	path := filepath.Join(f.eng.VolumeDir(containerName(n)), "home", ".codex", "auth.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("auth.json: %v, mode %v; want 0600", err, info.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	for _, token := range []string{login.AccessToken, login.RefreshToken, login.IDToken} {
		if strings.Contains(string(b), token) {
			t.Fatalf("auth.json holds the login's token %q", token)
		}
	}
	var auth struct {
		AuthMode    string            `json:"auth_mode"`
		APIKey      json.RawMessage   `json:"OPENAI_API_KEY"`
		Tokens      map[string]string `json:"tokens"`
		LastRefresh string            `json:"last_refresh"`
	}
	if err := json.Unmarshal(b, &auth); err != nil {
		t.Fatalf("auth.json %s: %v", b, err)
	}
	if auth.AuthMode != "chatgptAuthTokens" || string(auth.APIKey) != "null" || auth.Tokens["access_token"] != "outpost:credential:CODEX_ACCESS_TOKEN" ||
		auth.Tokens["refresh_token"] != "" || auth.Tokens["account_id"] != login.AccountID || auth.LastRefresh != clock.Now().Format(time.RFC3339) {
		t.Fatalf("auth.json is %s", b)
	}
	parts := strings.Split(auth.Tokens["id_token"], ".")
	if len(parts) != 3 || parts[2] != "placeholder" || jwtPart(t, parts[0])["alg"] != "none" {
		t.Fatalf("the id token is %q", auth.Tokens["id_token"])
	}
	claims := jwtPart(t, parts[1])
	authClaim, _ := json.Marshal(claims["https://api.openai.com/auth"])
	want, _ := json.Marshal(servertest.CodexAuthClaim)
	if claims["iss"] != "https://auth.openai.com" || claims["aud"] != "codex" || claims["exp"] != float64(clock.Now().Add(time.Hour).Unix()) ||
		claims["email"] != servertest.CodexEmail || string(authClaim) != string(want) {
		t.Fatalf("the id token's claims are %v", claims)
	}
}

func TestStartSession_CodexLoginLacksField(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	for _, field := range []string{"access_token", "refresh_token", "account_id"} {
		t.Run(field, func(t *testing.T) {
			var auth map[string]any
			_ = json.Unmarshal([]byte(servertest.CodexAuthJSON(t, time.Now().Add(time.Hour))), &auth)
			delete(auth["tokens"].(map[string]any), field)
			b, _ := json.Marshal(auth)
			_, key := f.s.MakeMember(t, "m-"+strings.ReplaceAll(field, "_", "-"))
			f.s.ConnectAccountCredential(t, key, "codex", "subscription", "login", string(b))
			n := f.create(t, key, map[string]any{"workspace": "web", "agent": "codex", "model": "gpt-5-codex", "prompt": "hello"}).Number
			f.waitState(t, n, "failed")
			if got, want := f.stored(t, n, "failure"), "codex login: auth.json lacks tokens."+field; got != want {
				t.Fatalf("the failure is %q, want %q", got, want)
			}
			if _, err := os.Stat(filepath.Join(f.eng.VolumeDir(containerName(n)), "home", ".codex", "auth.json")); err == nil {
				t.Fatal("the failed start wrote auth.json")
			}
		})
	}
}

// holdsAny reports where under dir, or in the execs of task n, any of the
// secrets is: "" for nowhere.
func (f *fixture) holdsAny(t *testing.T, n int64, secrets ...string) string {
	t.Helper()
	for _, e := range f.execsOf(n) {
		line := strings.Join(e.Cmd, " ")
		for k, v := range e.Env {
			line += "\n" + k + "=" + v
		}
		for _, s := range secrets {
			if strings.Contains(line, s) {
				return fmt.Sprintf("the exec %q", e.Cmd)
			}
		}
	}
	found := ""
	_ = filepath.WalkDir(f.eng.VolumeDir(containerName(n)), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found != "" {
			return nil
		}
		b, _ := os.ReadFile(path)
		for _, s := range secrets {
			if strings.Contains(string(b), s) {
				found = path
			}
		}
		return nil
	})
	return found
}

func TestStartSession_CredentialNowhere(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	for _, tc := range []struct{ login, agent, kind, model string }{
		{"nai", "claude-code", "api_key", "sonnet"},
		{"nas", "claude-code", "subscription", "opus"},
		{"noa", "codex", "api_key", "gpt-5"},
		{"nos", "codex", "subscription", "gpt-5-codex"},
	} {
		t.Run(tc.agent+" "+tc.kind, func(t *testing.T) {
			t.Parallel()
			_, key := f.s.MakeMember(t, tc.login)
			secrets := []string{servertest.AccountCredential("acct-" + tc.login)}
			if tc.agent == "codex" && tc.kind == "subscription" {
				auth := servertest.CodexAuthJSON(t, time.Now().Add(2*time.Hour))
				login, _ := accounts.ParseAuthJSON([]byte(auth))
				secrets = []string{login.AccessToken, login.RefreshToken, login.IDToken}
				f.s.ConnectAccountCredential(t, key, tc.agent, tc.kind, "acct-"+tc.login, auth)
			} else {
				f.s.ConnectAccount(t, key, tc.agent, tc.kind, "acct-"+tc.login)
			}
			n := f.create(t, key, map[string]any{"workspace": "web", "agent": tc.agent, "model": tc.model, "prompt": "hello"}).Number
			f.waitState(t, n, "idle")
			if !hasAgentText(f.transcript(t, key, n), "echo: hello") {
				t.Fatal("the turn did not run")
			}
			if where := f.holdsAny(t, n, secrets...); where != "" {
				t.Fatalf("%s holds the credential", where)
			}
		})
	}
}

// providerSecrets are the secrets given as placeholders, half a member's
// and half the team's.
var providerSecrets = []struct{ scope, name string }{
	{"member", "GOOGLE_API_KEY"}, {"member", "GH_TOKEN"}, {"member", "GITLAB_TOKEN"},
	{"team", "GEMINI_API_KEY"}, {"team", "OPENROUTER_API_KEY"}, {"team", "GITHUB_TOKEN"},
}

func TestStartSession_ProviderSecrets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", map[string]string{
		setupPath:  `env > "$HOME/setup.env"` + "\n",
		resumePath: `env > "$HOME/resume.env"` + "\n",
	})
	var values []string
	for _, ps := range providerSecrets {
		owner := ""
		if ps.scope == "member" {
			owner = f.memberID
		}
		values = append(values, "value-of-"+ps.name)
		f.sealSecret(t, ps.scope, owner, ps.name, "value-of-"+ps.name, nil)
	}
	// Any other secret is given as its value.
	f.sealSecret(t, "member", f.memberID, "NPM_TOKEN", "npm-value", nil)

	n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	f.waitState(t, n, "idle")
	vol := f.eng.VolumeDir(containerName(n))
	resume, agents := f.scriptExecs(n, resumePath), f.agentRuns(n)
	setup, clone := f.scriptExecs(n, setupPath), f.cloneExecs(n)
	if len(resume) == 0 || len(agents) == 0 || len(setup) == 0 || len(clone) == 0 {
		t.Fatalf("execs: %d resume, %d agent, %d setup, %d clone", len(resume), len(agents), len(setup), len(clone))
	}
	setupEnv, err := os.ReadFile(filepath.Join(vol, "home", "setup.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, ps := range providerSecrets {
		placeholder := "outpost:credential:" + ps.name
		holds(t, "resume", resume[0].Env, map[string]string{ps.name: placeholder})
		holds(t, "the agent", agents[0].Env, map[string]string{ps.name: placeholder})
		for what, env := range map[string]map[string]string{"setup": setup[0].Env, "the clone": clone[0].Env} {
			if _, ok := env[ps.name]; ok {
				t.Fatalf("%s was given %s", what, ps.name)
			}
		}
		if strings.Contains("\n"+string(setupEnv), "\n"+ps.name+"=") {
			t.Fatalf("setup's environment holds %s", ps.name)
		}
	}
	if where := f.holdsAny(t, n, values...); where != "" {
		t.Fatalf("%s holds a provider secret's value", where)
	}
	holds(t, "resume", resume[0].Env, map[string]string{"NPM_TOKEN": "npm-value"})
	holds(t, "the agent", agents[0].Env, map[string]string{"NPM_TOKEN": "npm-value"})
}

func TestStartSession_ProviderSecretsAudited(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	f.sealSecret(t, "member", f.memberID, "GH_TOKEN", "gh-value", nil)
	f.sealSecret(t, "team", "", "GEMINI_API_KEY", "gemini-value", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	f.waitState(t, n, "idle")
	got := map[string]int{}
	for _, e := range f.auditOfTask(t, "secret.use", n) {
		if e.Actor.ID != f.memberID {
			t.Fatalf("the secret.use entry %+v is not by the task's owner", e)
		}
		got[e.Subject.Kind+" "+e.Subject.ID]++
	}
	for _, want := range []string{"member_secret " + f.memberID + ":GH_TOKEN", "team_secret GEMINI_API_KEY"} {
		if got[want] != 1 {
			t.Fatalf("the audit log holds %d secret.use entries of %s, want 1: %v", got[want], want, got)
		}
	}
}

func TestStartSession_AgentCredential(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)

	cases := []struct {
		login, agent, kind, model string
		// where the credential must be: an environment variable, or ""
		// for $HOME/.codex/auth.json.
		variable string
	}{
		{"cai", "claude-code", "api_key", "sonnet", "ANTHROPIC_API_KEY"},
		{"cas", "claude-code", "subscription", "opus", "CLAUDE_CODE_OAUTH_TOKEN"},
		{"coa", "codex", "api_key", "gpt-5", "OPENAI_API_KEY"},
		{"cos", "codex", "subscription", "gpt-5-codex", ""},
	}
	for _, tc := range cases {
		t.Run(tc.agent+" "+tc.kind, func(t *testing.T) {
			t.Parallel()
			_, key := f.s.MakeMember(t, tc.login)
			credential := servertest.AccountCredential("acct-" + tc.login)
			var login accounts.Tokens
			if tc.variable == "" {
				// A Codex subscription is a ChatGPT login's auth.json.
				credential = servertest.CodexAuthJSON(t, time.Now().Add(2*time.Hour))
				login, _ = accounts.ParseAuthJSON([]byte(credential))
				f.s.ConnectAccountCredential(t, key, tc.agent, tc.kind, "acct-"+tc.login, credential)
			} else {
				f.s.ConnectAccount(t, key, tc.agent, tc.kind, "acct-"+tc.login)
			}
			v := f.create(t, key, map[string]any{"workspace": "web", "agent": tc.agent, "model": tc.model, "prompt": "hello"})
			n := v.Number
			f.waitState(t, n, "idle")

			home := filepath.Join(f.eng.VolumeDir(containerName(n)), "home")
			rec, err := agenttest.ReadRecord(home)
			if err != nil || len(rec.Runs) == 0 {
				t.Fatalf("the fake agent's record: %+v, %v", rec, err)
			}
			run := rec.Runs[0]
			auth, _ := os.ReadFile(filepath.Join(home, ".codex", "auth.json"))
			for _, place := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", ""} {
				got := run.Env[place]
				if place == "" {
					got = string(auth)
				}
				if place == "" && tc.variable == "" {
					// The container's auth.json holds none of the login's
					// tokens.
					for _, token := range []string{login.AccessToken, login.RefreshToken, login.IDToken} {
						if token == "" || strings.Contains(got, token) {
							t.Errorf("auth.json holds the login's token %q", token)
						}
					}
					continue
				}
				// The credential stays on the server: its variable holds the
				// placeholder, and no place the credential.
				if got == credential {
					t.Errorf("%q holds the credential", place)
				}
				if place != "" && (got == "outpost:credential:"+place) != (place == tc.variable) {
					t.Errorf("%q holds %q; the placeholder belongs there: %v", place, got, place == tc.variable)
				}
			}
			if tc.agent == "codex" && tc.kind == "api_key" && run.Env["CODEX_API_KEY"] != "outpost:credential:CODEX_API_KEY" {
				t.Errorf("CODEX_API_KEY holds %q, want its placeholder", run.Env["CODEX_API_KEY"])
			}
			if tc.variable == "" {
				info, err := os.Stat(filepath.Join(home, ".codex", "auth.json"))
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("auth.json: %v, mode %v, want 0600", err, info.Mode().Perm())
				}
			}
			args := strings.Join(run.Args, " ")
			want := []string{"--model " + tc.model}
			if tc.agent == "claude-code" {
				want = append(want, "-p", "--input-format stream-json", "--output-format stream-json", "--verbose",
					"--permission-mode bypassPermissions", "--session-id ")
			} else {
				want = append(want, "exec", "--json", "--dangerously-bypass-approvals-and-sandbox")
			}
			for _, w := range want {
				if !strings.Contains(" "+args+" ", " "+w) {
					t.Errorf("args %q lack %q", args, w)
				}
			}
			if len(run.Messages) == 0 || run.Messages[0].Text != "hello" {
				t.Errorf("the agent's first message %+v, want hello", run.Messages)
			}
			if tc.agent == "claude-code" {
				i := slices.Index(run.Args, "--session-id")
				if i < 0 || i+1 >= len(run.Args) || uuid.Validate(run.Args[i+1]) != nil || f.stored(t, n, "session_id") != run.Args[i+1] {
					t.Errorf("args %q, want --session-id with a uuid, the task's stored session id %q", run.Args, f.stored(t, n, "session_id"))
				}
			}
			if tc.agent == "codex" {
				threads, _ := os.ReadDir(filepath.Join(home, ".fakeagent-sessions"))
				if len(threads) != 1 || f.stored(t, n, "agent_session_id") != threads[0].Name() {
					t.Errorf("agent_session_id %q, want the thread the agent printed %v", f.stored(t, n, "agent_session_id"), threads)
				}
			}
			if !hasAgentText(f.transcript(t, key, n), "echo: hello") {
				t.Errorf("the transcript holds no agent event with the fake agent's answer")
			}
		})
	}
	t.Run("working during the turn", func(t *testing.T) {
		t.Parallel()
		n := f.create(t, f.memberKey, taskBody("web", "sleep 2", nil)).Number
		f.waitState(t, n, "working")
		if hasAgentText(f.transcript(t, f.memberKey, n), "echo: sleep 2") {
			t.Fatal("the task was working after its turn's answer")
		}
		f.waitState(t, n, "idle")
		if !hasAgentText(f.transcript(t, f.memberKey, n), "echo: sleep 2") {
			t.Fatal("the task was idle before its turn's answer")
		}
	})
}
