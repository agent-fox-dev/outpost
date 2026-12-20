package tasks_test

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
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
			wantResume["HOME"], wantResume["PATH"] = homeDir, agent.Path
			if !maps.Equal(resume[0].Env, wantResume) {
				rt.Fatalf("task %d: resume's environment %v, want %v", n, resume[0].Env, wantResume)
			}
			wantAgent := maps.Clone(wantResume)
			wantAgent["ANTHROPIC_API_KEY"] = credentialOf[task.owner]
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

	t.Run("reserved names", func(t *testing.T) {
		if _, err := f.s.DB().SqlDB.Exec(`DELETE FROM outpost_secrets`); err != nil {
			t.Fatal(err)
		}
		for _, name := range reserved {
			f.sealSecret(t, "team", "", name, "team-"+name, nil)
			f.sealSecret(t, "member", f.memberID, name, "own-"+name, nil)
		}
		v := f.create(t, f.memberKey, taskBody("one", "hi", nil))
		f.waitState(t, v.Number, "idle")
		agents := f.agentExecs(v.Number)
		if len(agents) != 1 {
			t.Fatalf("%d agent execs, want one", len(agents))
		}
		env := agents[0].Env
		if env["HOME"] != homeDir || env["PATH"] != agent.Path || env["ANTHROPIC_API_KEY"] != servertest.AccountCredential("mine") {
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
		for _, name := range reserved {
			if text := "secret " + name + " is named like a variable Outpost sets; not given"; !notices[text] {
				t.Errorf("no notice %q", text)
			}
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
			f.s.ConnectAccount(t, key, tc.agent, tc.kind, "acct-"+tc.login)
			credential := servertest.AccountCredential("acct-" + tc.login)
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
				if want := place == tc.variable; (got == credential) != want {
					t.Errorf("%q holds %q; the credential belongs there: %v", place, got, want)
				}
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
