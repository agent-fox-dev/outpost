package tasks_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/audit"
)

func TestScripts_SetupOnceResumeEveryStart(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		setup, resume bool
		first, later  []string
	}{
		{"both scripts", true, true, []string{"setup", "resume"}, []string{"setup", "resume", "resume"}},
		{"only resume", false, true, []string{"resume"}, []string{"resume", "resume"}},
		{"neither", false, false, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var setup, resume string
			if tc.setup {
				setup = appendTo("ran", "setup")
			}
			if tc.resume {
				resume = appendTo("ran", "resume")
			}
			f.gitWorkspace(t, "web", scripts(setup, resume))
			v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
			n := v.Number
			f.waitState(t, n, "idle")

			if got := lines(f.volumeFile(t, n, "home/ran")); !slices.Equal(got, tc.first) {
				t.Fatalf("ran %q, want %q", got, tc.first)
			}
			runs := append(f.scriptExecs(n, setupPath), f.scriptExecs(n, resumePath)...)
			if len(runs) != len(tc.first) {
				t.Fatalf("%d script execs, want %d", len(runs), len(tc.first))
			}
			for _, e := range runs {
				if e.Workdir != repoDir || e.User != agentUser {
					t.Errorf("script exec %q in %q as %q, want %s as %s", e.Cmd, e.Workdir, e.User, repoDir, agentUser)
				}
			}
			events := ofKind(f.transcript(t, f.memberKey, n), "script")
			var names []string
			for _, e := range events {
				names = append(names, e.Data["name"].(string))
				if e.Data["exit_code"] != float64(0) {
					t.Errorf("script event %v, want exit_code 0", e.Data)
				}
			}
			if !slices.Equal(names, tc.first) {
				t.Fatalf("script events %q, want %q", names, tc.first)
			}

			branch := f.git(t, n, "rev-parse", "HEAD")
			if err := f.eng.Remove(bg(), f.stored(t, n, "container_id")); err != nil {
				t.Fatal(err)
			}
			if err := f.s.Tasks().Start(bg(), n); err != nil {
				t.Fatalf("Start: %v", err)
			}
			f.waitState(t, n, "idle")
			if got := lines(f.volumeFile(t, n, "home/ran")); !slices.Equal(got, tc.later) {
				t.Fatalf("ran %q after the second start, want %q", got, tc.later)
			}
			if clones := f.cloneExecs(n); len(clones) != 1 {
				t.Fatalf("%d clones, want the first start's only", len(clones))
			}
			if got := f.git(t, n, "rev-parse", "HEAD"); got != branch {
				t.Fatalf("the branch moved from %s to %s", branch, got)
			}
			if b := f.git(t, n, "rev-parse", "--abbrev-ref", "HEAD"); b != fmt.Sprintf("outpost/%d", n) {
				t.Fatalf("the repository is on %q", b)
			}
		})
	}
}

func TestScripts_OnlyResumeGetsSecrets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.s.SetSecret(t, f.memberKey, "/api/v1/me/secrets", "GH_TOKEN", "gh-value")
	f.s.SetSecret(t, f.adminKey, "/api/v1/team/secrets", "NPM_TOKEN", "npm-value")
	f.gitWorkspace(t, "web", scripts(`env > "$HOME/setup.env"`+"\n", `env > "$HOME/resume.env"`+"\n"))
	v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
	f.waitState(t, v.Number, "idle")

	resume := lines(f.volumeFile(t, v.Number, "home/resume.env"))
	for _, kv := range []string{"GH_TOKEN=gh-value", "NPM_TOKEN=npm-value"} {
		if !slices.Contains(resume, kv) {
			t.Errorf("resume's environment lacks %s: %q", kv, resume)
		}
	}
	setup := f.volumeFile(t, v.Number, "home/setup.env")
	if setup == "" {
		t.Fatal("setup did not run")
	}
	clones := f.cloneExecs(v.Number)
	if len(clones) != 1 {
		t.Fatalf("%d clones, want one", len(clones))
	}
	for _, name := range []string{"GH_TOKEN", "NPM_TOKEN"} {
		if strings.Contains(setup, name+"=") {
			t.Errorf("setup was given %s", name)
		}
		if _, ok := clones[0].Env[name]; ok {
			t.Errorf("the clone was given %s", name)
		}
	}
}

func TestScripts_FailureIsShownAndTheTaskGoesOn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	setup := "i=1\nwhile [ $i -le 250 ]; do echo $i; i=$((i+1)); done\nexit 4\n"
	f.gitWorkspace(t, "web", scripts(setup, "true\n"))
	v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
	f.waitState(t, v.Number, "idle")

	var want []string
	for i := 51; i <= 250; i++ {
		want = append(want, fmt.Sprint(i))
	}
	got := f.get(t, f.memberKey, v.Number).Scripts
	if len(got) != 2 || got[0].Name != "setup" || got[0].ExitCode != 4 || got[1].Name != "resume" || got[1].ExitCode != 0 {
		t.Fatalf("scripts %+v, want setup exit 4 then resume exit 0", got)
	}
	if tail := lines(got[0].OutputTail); !slices.Equal(tail, want) {
		t.Fatalf("setup's output_tail holds %d lines from %q, want lines 51 to 250", len(tail), tail[:min(len(tail), 1)])
	}
	events := f.transcript(t, f.memberKey, v.Number)
	if scriptEvents := ofKind(events, "script"); len(scriptEvents) != 2 || scriptEvents[0].Data["exit_code"] != float64(4) {
		t.Fatalf("script events %+v, want setup's with exit code 4 and resume's", scriptEvents)
	}
	if !hasAgentText(events, "echo: hi") {
		t.Fatal("the agent did not answer the prompt")
	}
}

func TestScripts_SetupRerunOnlyOnRequest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", scripts(appendTo("ran", "setup"), appendTo("ran", "resume")))
	v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
	n := v.Number
	f.waitState(t, n, "idle")
	if got := lines(f.volumeFile(t, n, "home/ran")); !slices.Equal(got, []string{"setup", "resume"}) {
		t.Fatalf("ran %q, want [setup resume]", got)
	}

	path := fmt.Sprintf("/api/v1/tasks/%d/setup", n)
	r := f.s.Do(t, http.MethodPost, path, f.memberKey, nil)
	if r.Status != http.StatusAccepted || len(r.Body) != 0 {
		t.Fatalf("POST setup: %d %q, want 202 with an empty body", r.Status, r.Body)
	}
	eventually(t, "setup ran again", func() bool { return len(lines(f.volumeFile(t, n, "home/ran"))) == 3 })
	if got := lines(f.volumeFile(t, n, "home/ran")); !slices.Equal(got, []string{"setup", "resume", "setup"}) {
		t.Fatalf("ran %q, want [setup resume setup]", got)
	}
	eventually(t, "a second setup script event", func() bool {
		count := 0
		for _, e := range ofKind(f.transcript(t, f.memberKey, n), "script") {
			if e.Data["name"] == "setup" {
				count++
			}
		}
		return count == 2
	})

	_, otherKey := f.s.MakeMember(t, "noor")
	r = f.s.Do(t, http.MethodPost, path, otherKey, nil)
	if r.Status != http.StatusNotFound || r.ErrorMessage() != "task not found" {
		t.Fatalf("POST setup as another member: %d %q, want 404 \"task not found\"", r.Status, r.ErrorMessage())
	}

	busy := f.create(t, f.memberKey, taskBody("web", "sleep 2", nil))
	f.waitState(t, busy.Number, "working")
	r = f.s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/setup", busy.Number), f.memberKey, nil)
	if r.Status != http.StatusAccepted {
		t.Fatalf("POST setup while working: %d %s, want 202", r.Status, r.Body)
	}
	f.waitState(t, busy.Number, "idle")
	var setups []int64
	var result int64
	for _, e := range f.transcript(t, f.memberKey, busy.Number) {
		switch {
		case e.Kind == "script" && e.Data["name"] == "setup":
			setups = append(setups, e.Seq)
		case e.Kind == "result":
			result = e.Seq
		}
	}
	if len(setups) != 2 || setups[1] > result {
		t.Fatalf("setup events at %v and the turn's result at %d: the rerun did not run alongside the turn", setups, result)
	}
}

func TestScripts_RecordsSecretAndTeamKeyUse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	key := f.s.AddTeamKey(t, f.adminKey, "codex", "shared")
	f.s.SetSecret(t, f.memberKey, "/api/v1/me/secrets", "GH_TOKEN", "own")
	f.s.SetSecret(t, f.adminKey, "/api/v1/team/secrets", "GH_TOKEN", "team")
	f.s.SetSecret(t, f.adminKey, "/api/v1/team/secrets", "NPM_TOKEN", "npm")
	f.gitWorkspace(t, "web", nil)

	v := f.create(t, f.memberKey, taskBody("web", "hi", map[string]any{"agent": "codex", "model": "gpt-5"}))
	f.waitState(t, v.Number, "idle")
	uses := f.auditOfTask(t, audit.ActionSecretUse, v.Number)
	var subjects []string
	for _, e := range uses {
		subjects = append(subjects, e.Subject.Kind+" "+e.Subject.ID)
		if e.Actor.Kind != "member" || e.Actor.ID != f.memberID {
			t.Errorf("secret.use by %+v, want the owner", e.Actor)
		}
	}
	slices.Sort(subjects)
	if want := []string{"member_secret " + f.memberID + ":GH_TOKEN", "team_secret NPM_TOKEN"}; !slices.Equal(subjects, want) {
		t.Fatalf("secret.use subjects %q, want %q", subjects, want)
	}
	team := f.auditOfTask(t, audit.ActionTeamAccountUse, v.Number)
	if len(team) != 1 || team[0].Subject.Kind != "team_key" || team[0].Subject.ID != key.ID || team[0].Actor.ID != f.memberID {
		t.Fatalf("team_account.use entries %+v, want one of the team key %s by the owner", team, key.ID)
	}

	own := f.create(t, f.memberKey, taskBody("web", "hi", nil))
	f.waitState(t, own.Number, "idle")
	if team := f.auditOfTask(t, audit.ActionTeamAccountUse, own.Number); len(team) != 0 {
		t.Fatalf("a task on the member's own account recorded %+v", team)
	}
	if uses := f.auditOfTask(t, audit.ActionSecretUse, own.Number); len(uses) != 2 {
		t.Fatalf("the second task recorded %d secret.use entries, want 2", len(uses))
	}
}
