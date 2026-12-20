package tasks_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/servertest"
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
	// A provider secret is given as its placeholder.
	for _, kv := range []string{"GH_TOKEN=outpost:credential:GH_TOKEN", "NPM_TOKEN=npm-value"} {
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

// caFile reads the volume's file of task n under home/.outpost, failing
// the test unless its mode is 0644.
func (f *fixture) caFile(t *testing.T, n int64, name string) string {
	t.Helper()
	path := filepath.Join(f.eng.VolumeDir(containerName(n)), "home", ".outpost", name)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("%s has mode %o, want 644", name, info.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// repoFile reads the file of task n's repository.
func (f *fixture) repoFile(t *testing.T, n int64, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.eng.VolumeDir(containerName(n)), "repo", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// copyCA is a script line copying the CA files into the repository's
// directory dir.
func copyCA(dir string) string {
	return `mkdir -p ` + dir + ` && cp "$HOME/.outpost/ca.pem" "$HOME/.outpost/ca-bundle.pem" ` + dir + "/\n"
}

func TestScripts_CAFilesBeforeTheScripts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "first.crt"), filepath.Join(dir, "second.crt"), filepath.Join(dir, "third.crt")}
	for _, tc := range []struct {
		name  string
		exist []int
		first int
	}{
		{"all three exist", []int{0, 1, 2}, 0},
		{"only the second", []int{1}, 1},
		{"only the third", []int{2}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bundles := make([]string, len(paths))
			for i := range paths {
				bundles[i] = filepath.Join(t.TempDir(), filepath.Base(paths[i]))
			}
			for _, i := range tc.exist {
				if err := os.WriteFile(bundles[i], []byte(fmt.Sprintf("bundle %d of %s\n", i, tc.name)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			f := newFixture(t, servertest.WithCABundlePaths(bundles...))
			f.gitWorkspace(t, "web", scripts(copyCA(".setup-saw"), copyCA(".resume-saw")))
			// The first start fails at resume, after setup ran.
			f.eng.FailExec(".agents/resume", "resume could not run")
			n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
			f.waitState(t, n, "failed")

			ca := string(f.s.ProxyCA())
			bundle := fmt.Sprintf("bundle %d of %s\n", tc.first, tc.name) + ca
			if got := f.caFile(t, n, "ca.pem"); got != ca {
				t.Fatalf("ca.pem is %q, want the CA", got)
			}
			if got := f.caFile(t, n, "ca-bundle.pem"); got != bundle {
				t.Fatalf("ca-bundle.pem is %q, want %q", got, bundle)
			}
			if f.repoFile(t, n, ".setup-saw/ca.pem") != ca || f.repoFile(t, n, ".setup-saw/ca-bundle.pem") != bundle {
				t.Fatal("setup did not see the CA files")
			}
			execs := f.execsOf(n)
			named, setup := -1, -1
			for i, e := range execs {
				line := strings.Join(e.Cmd, " ")
				if named < 0 && strings.Contains(line, bundles[0]) && strings.Contains(line, bundles[1]) && strings.Contains(line, bundles[2]) {
					named = i
				}
				if setup < 0 && isScriptRun(e, setupPath) {
					setup = i
				}
			}
			if named < 0 || setup < 0 || named > setup {
				t.Fatalf("the exec naming the bundle paths is exec %d, setup exec %d; want it before setup", named, setup)
			}

			// The retry writes both files again before resume runs.
			for _, name := range []string{"ca.pem", "ca-bundle.pem"} {
				if err := os.Remove(filepath.Join(f.eng.VolumeDir(containerName(n)), "home", ".outpost", name)); err != nil {
					t.Fatal(err)
				}
			}
			f.eng.Clear()
			if r := f.retry(t, n); r.Status != http.StatusAccepted {
				t.Fatalf("retrying: status %d %s", r.Status, r.Body)
			}
			f.waitState(t, n, "idle")
			if f.repoFile(t, n, ".resume-saw/ca.pem") != ca || f.repoFile(t, n, ".resume-saw/ca-bundle.pem") != bundle {
				t.Fatal("resume did not see the CA files written again")
			}
			if f.caFile(t, n, "ca.pem") != ca || f.caFile(t, n, "ca-bundle.pem") != bundle {
				t.Fatal("the retry did not write the CA files again")
			}
		})
	}
}

func TestScripts_NoCABundle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := newFixture(t, servertest.WithCABundlePaths(filepath.Join(dir, "a.crt"), filepath.Join(dir, "b.crt"), filepath.Join(dir, "c.crt")))
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	f.waitState(t, n, "idle")
	if ca, bundle := f.caFile(t, n, "ca.pem"), f.caFile(t, n, "ca-bundle.pem"); ca != string(f.s.ProxyCA()) || bundle != ca {
		t.Fatalf("ca.pem %q and ca-bundle.pem %q, want both the CA", ca, bundle)
	}
	count := 0
	for _, e := range ofKind(f.transcript(t, f.memberKey, n), "notice") {
		if e.Data["text"] == "the image has no CA bundle; only Outpost's CA is trusted" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the notice appears %d times, want once", count)
	}
}
