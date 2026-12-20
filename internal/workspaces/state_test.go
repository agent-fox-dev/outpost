package workspaces_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// recheck asks for a recheck of the workspace ref with the Admin's key.
func (f *fixture) recheck(t *testing.T, ref string) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, "/api/v1/workspaces/"+ref+"/recheck", f.adminKey, nil)
}

// mustRecheck rechecks the workspace ref and returns its view, failing the
// test on anything but 200.
func (f *fixture) mustRecheck(t *testing.T, ref string) map[string]any {
	t.Helper()
	r := f.recheck(t, ref)
	if r.Status != http.StatusOK {
		t.Fatalf("rechecking %s: status %d: %s", ref, r.Status, r.Body)
	}
	var v map[string]any
	r.JSON(t, &v)
	return v
}

// workspace reads the workspace ref with the member's key, failing the
// test on anything but 200.
func (f *fixture) workspace(t *testing.T, ref string) map[string]any {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/"+ref, f.memberKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("reading %s: status %d: %s", ref, r.Status, r.Body)
	}
	var v map[string]any
	r.JSON(t, &v)
	return v
}

// issues asks for the open issues of the workspace ref with the member's
// key.
func (f *fixture) issues(t *testing.T, ref string) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodGet, "/api/v1/workspaces/"+ref+"/issues", f.memberKey, nil)
}

// wantState fails the test unless the view's state is state and its
// state_reason is reason, or starts with it when prefix.
func wantState(t *testing.T, v map[string]any, state, reason string, prefix bool) {
	t.Helper()
	got, _ := v["state_reason"].(string)
	if v["state"] != state || (prefix && !strings.HasPrefix(got, reason)) || (!prefix && got != reason) {
		t.Fatalf("state %v %q, want %s %q (prefix %v)", v["state"], got, state, reason, prefix)
	}
}

// wantPrefix fails the test unless r is status with a message starting
// with prefix.
func wantPrefix(t *testing.T, r *servertest.Response, status int, prefix string) {
	t.Helper()
	if r.Status != status || !strings.HasPrefix(r.ErrorMessage(), prefix) {
		t.Fatalf("got %d %q, want %d %q... (body %s)", r.Status, r.ErrorMessage(), status, prefix, r.Body)
	}
}

func TestRecheck_SetsState(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	weakProtection := &fakegithub.Protection{Contexts: []string{"ci"}}
	threeProtection := &fakegithub.Protection{Contexts: outpostChecks}

	cases := []struct {
		name string
		// arrange returns the registration body and what changes once the
		// workspace is registered.
		arrange func(t *testing.T, name string) (map[string]any, func(t *testing.T))
		state   string
		reason  string
		prefix  bool
		// check asserts more of the recheck's answer.
		check func(t *testing.T, name string, v map[string]any)
	}{
		{"the health command now exits 1", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b, repo := githubBody(t, f.github, name)
			b["health_command"] = "test ! -f BROKEN"
			return b, func(t *testing.T) { repo.Commit(t, "main", map[string]string{"BROKEN": "yes"}, "break") }
		}, "red", "check health failed: exit code 1", true, nil},
		{"the hub now refuses the stored credential", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			p := fakeparley.New(t)
			b := parleyBody(t, p, name)
			return b, func(*testing.T) { p.SetToken("parley_pat_t1_rotated") }
		}, "red", "check reachable failed: hub answered 401: ", true, nil},
		{"parley main diverged", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b := parleyBody(t, f.parley, name)
			return b, func(*testing.T) {
				f.parley.SetSync(name, fakeparley.SyncBranch{Name: "main", Result: "diverged"})
			}
		}, "red", "check default_branch failed: main diverged from origin", false, nil},
		{"the parley policy no longer requires outpost-review", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b := parleyBody(t, f.parley, name)
			return b, func(*testing.T) {
				f.parley.SetPolicy(name, fakeparley.Policy{Revision: 2, Default: fakeparley.Requirement{
					Checks: []string{"outpost-gate", "outpost-release"}, FreshChecks: true,
				}})
			}
		}, "held", "check policy failed: ", true, func(t *testing.T, name string, v map[string]any) {
			if puts := f.parley.PolicyPuts(name); len(puts) != 0 {
				t.Errorf("the recheck wrote the policy %d times", len(puts))
			}
			if v["items_allowed"] != true {
				t.Errorf("items_allowed %v, want true", v["items_allowed"])
			}
		}},
		{"every check passes again after red", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b := parleyBody(t, f.parley, name)
			return b, func(t *testing.T) {
				f.parley.SetSync(name, fakeparley.SyncBranch{Name: "main", Result: "diverged"})
				wantState(t, f.mustRecheck(t, name), "red", "check default_branch failed: main diverged from origin", false)
				f.parley.SetSync(name)
			}
		}, "green", "", false, nil},
		{"the hub's own rules are read again", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b := parleyBody(t, f.parley, name)
			return b, func(*testing.T) {
				three := fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true}
				f.parley.SetPolicy(name, fakeparley.Policy{Revision: 2, Default: three, Rules: []fakeparley.Rule{
					{Name: "docs", Paths: []string{"docs/**"}, Require: three},
				}})
			}
		}, "green", "", false, func(t *testing.T, name string, v map[string]any) {
			want := []protectedPath{{ID: "hub:docs", Glob: "docs/**", Origin: "hub", Rule: "docs"}}
			for _, view := range []map[string]any{v, f.workspace(t, name)} {
				if got := pathsOf(t, view); !reflect.DeepEqual(got, want) {
					t.Errorf("protected_paths %+v, want %+v", got, want)
				}
			}
		}},
		{"github protection now requires the checks after a weak registration", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b, _ := githubBody(t, f.github, name)
			f.github.SetProtection("acme/"+name, "main", weakProtection)
			return b, func(*testing.T) { f.github.SetProtection("acme/"+name, "main", threeProtection) }
		}, "green", "", false, func(t *testing.T, name string, v map[string]any) {
			wantItems(t, v, true, "", false, []string{})
		}},
		{"github protection drops the checks", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b, _ := githubBody(t, f.github, name)
			return b, func(*testing.T) { f.github.SetProtection("acme/"+name, "main", weakProtection) }
		}, "green", "", false, func(t *testing.T, name string, v map[string]any) {
			wantItems(t, v, false, weakReason, false, outpostChecks)
			id := v["id"].(string)
			if err := workspaces.AllowItems(context.Background(), f.s.DB().SqlDB, id); err == nil || err.Error() != weakReason {
				t.Errorf("AllowItems: %v, want %q", err, weakReason)
			}
		}},
		{"github protection still lacks the checks, weak policy accepted", func(t *testing.T, name string) (map[string]any, func(t *testing.T)) {
			b, _ := githubBody(t, f.github, name)
			f.github.SetProtection("acme/"+name, "main", weakProtection)
			b["accept_weak_policy"] = true
			return b, func(*testing.T) {}
		}, "green", "", false, func(t *testing.T, name string, v map[string]any) {
			wantItems(t, v, true, acceptedReason, true, outpostChecks)
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("recheck-%d", i)
			body, change := tc.arrange(t, name)
			registered := f.mustRegister(t, body)
			change(t)

			v := f.mustRecheck(t, registered["id"].(string))
			wantState(t, v, tc.state, tc.reason, tc.prefix)
			if v["id"] != registered["id"] || v["name"] != name {
				t.Errorf("the recheck answered %v %v, want the workspace %v", v["id"], v["name"], registered["id"])
			}
			stored := f.workspace(t, name)
			if stored["state"] != v["state"] || stored["state_reason"] != v["state_reason"] {
				t.Errorf("stored state %v %q, answered %v %q", stored["state"], stored["state_reason"], v["state"], v["state_reason"])
			}
			if tc.check != nil {
				tc.check(t, name, v)
			}
		})
	}
}

// wantItems fails the test unless the view's work items fields are those
// given.
func wantItems(t *testing.T, v map[string]any, allowed bool, reason string, weak bool, required []string) {
	t.Helper()
	if v["items_allowed"] != allowed || v["items_reason"] != reason || v["weak_policy"] != weak {
		t.Errorf("items_allowed %v, items_reason %q, weak_policy %v, want %v, %q, %v",
			v["items_allowed"], v["items_reason"], v["weak_policy"], allowed, reason, weak)
	}
	if got := strs(t, v["required_checks"]); !slices.Equal(got, required) {
		t.Errorf("required_checks %v, want %v", got, required)
	}
}

// remarshal decodes the decoded JSON value v into out.
func remarshal(t *testing.T, v, out any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		t.Fatalf("reading %v: %v", v, err)
	}
}

// pathsOf reads the view's protected_paths.
func pathsOf(t *testing.T, v map[string]any) []protectedPath {
	t.Helper()
	var out []protectedPath
	remarshal(t, v["protected_paths"], &out)
	return out
}

func TestState_SurvivesRestart(t *testing.T) {
	t.Parallel()
	configDir, dataDir := t.TempDir(), t.TempDir()
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)

	var id, key, reason string
	before := t.Run("before the restart", func(t *testing.T) {
		s := servertest.New(t, servertest.WithDirs(configDir, dataDir))
		_, key = s.AdminKey(t)
		f := &fixture{s: s, adminKey: key, memberKey: key}
		b := baseBody("restarted", "git", srv.RepoURL())
		b["health_command"] = "test ! -f BROKEN"
		id = f.mustRegister(t, b)["id"].(string)
		repo.Commit(t, "main", map[string]string{"BROKEN": "yes"}, "break")
		v := f.mustRecheck(t, id)
		wantState(t, v, "red", "check health failed: exit code 1", true)
		reason = v["state_reason"].(string)
	})
	if !before {
		t.Fatal("the workspace was not rechecked into red before the restart")
	}

	s := servertest.New(t, servertest.WithDirs(configDir, dataDir))
	f := &fixture{s: s, adminKey: key, memberKey: key}
	wantState(t, f.workspace(t, id), "red", reason, false)
}

func TestCapabilities_PerHub(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	type capability struct {
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
	}
	noForks := capability{false, "this hub has no forks; task branches are used"}
	cases := []struct {
		name  string
		body  func(t *testing.T) map[string]any
		wants map[string]capability
	}{
		{"parley", func(t *testing.T) map[string]any { return parleyBody(t, f.parley, "caps-parley") },
			map[string]capability{"issues": {true, ""}, "ci": {true, ""}, "forks": {true, ""}}},
		{"github", func(t *testing.T) map[string]any { b, _ := githubBody(t, f.github, "caps-github"); return b },
			map[string]capability{"issues": {true, ""}, "ci": {true, ""}, "forks": noForks}},
		{"git", func(t *testing.T) map[string]any { b, _, _ := gitBody(t, "caps-git"); return b },
			map[string]capability{
				"issues": {false, "plain Git has no issues"},
				"ci":     {false, "plain Git reports no CI"},
				"forks":  noForks,
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registered := f.mustRegister(t, tc.body(t))
			id := registered["id"].(string)
			for _, view := range []struct {
				name string
				v    map[string]any
			}{
				{"registration", registered},
				{"read", f.workspace(t, id)},
				{"recheck", f.mustRecheck(t, id)},
			} {
				var got map[string]capability
				remarshal(t, view.v["capabilities"], &got)
				if !reflect.DeepEqual(got, tc.wants) {
					t.Errorf("%s: capabilities %+v, want %+v", view.name, got, tc.wants)
				}
			}
		})
	}
}

// issue is an entry of the issues a workspace answers.
type issue struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
}

func TestIssues_FromTheHub(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	t.Run("parley", func(t *testing.T) {
		t.Parallel()
		p := fakeparley.New(t)
		p.SetIssuePageSize(2)
		b := parleyBody(t, p, "issues-parley")
		p.AddIssue("issues-parley", fakeparley.Issue{Number: 3, Title: "Third"})
		p.AddIssue("issues-parley", fakeparley.Issue{Number: 1, Title: "First"})
		p.AddIssue("issues-parley", fakeparley.Issue{Number: 2, Title: "Closed", State: "closed"})
		p.AddIssue("issues-parley", fakeparley.Issue{Number: 4, Title: "A change", IsPR: true})
		f.mustRegister(t, b)

		got := wantIssues(t, f.issues(t, "issues-parley"))
		want := []issue{
			{1, "First", "https://forge.example/acme/issues-parley/issues/1"},
			{3, "Third", "https://forge.example/acme/issues-parley/issues/3"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("issues %+v, want %+v", got, want)
		}
		pages := p.RequestsTo(fakeparley.RouteIssues)
		if len(pages) != 2 {
			t.Fatalf("%d pages read, want 2", len(pages))
		}
		if !strings.Contains(pages[1].Query, "cursor=2") {
			t.Errorf("the second page was asked as %q, want the first page's next_cursor", pages[1].Query)
		}
	})
	t.Run("github", func(t *testing.T) {
		t.Parallel()
		g := fakegithub.New(t)
		g.SetPageSize(2)
		b, _ := githubBody(t, g, "issues-github")
		g.AddIssue("acme/issues-github", fakegithub.Issue{Number: 3, Title: "Third"})
		g.AddIssue("acme/issues-github", fakegithub.Issue{Number: 1, Title: "First"})
		g.AddIssue("acme/issues-github", fakegithub.Issue{Number: 4, Title: "A change", PullRequest: true})
		g.AddIssue("acme/issues-github", fakegithub.Issue{Number: 2, Title: "Closed", State: "closed"})
		f.mustRegister(t, b)

		got := wantIssues(t, f.issues(t, "issues-github"))
		want := []issue{
			{1, "First", "https://github.example/acme/issues-github/issues/1"},
			{3, "Third", "https://github.example/acme/issues-github/issues/3"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("issues %+v, want %+v", got, want)
		}
		pages := g.RequestsTo(fakegithub.RouteIssues)
		if len(pages) != 2 {
			t.Fatalf("%d pages read, want 2", len(pages))
		}
		for _, q := range []string{"state=open", "per_page=100"} {
			if !strings.Contains(pages[0].Query, q) {
				t.Errorf("the issues were asked as %q, want %s", pages[0].Query, q)
			}
		}
	})
}

// wantIssues reads the issues of a 200 answer holding only number, title
// and url, failing the test otherwise.
func wantIssues(t *testing.T, r *servertest.Response) []issue {
	t.Helper()
	if r.Status != http.StatusOK {
		t.Fatalf("status %d: %s", r.Status, r.Body)
	}
	var raw struct {
		Issues []map[string]any `json:"issues"`
	}
	r.JSON(t, &raw)
	for _, is := range raw.Issues {
		if len(is) != 3 {
			t.Errorf("an issue holds %v, want number, title and url", is)
		}
	}
	var out struct {
		Issues []issue `json:"issues"`
	}
	r.JSON(t, &out)
	return out.Issues
}

func TestIssues_UnavailableOnPlainGit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b, _, srv := gitBody(t, "issues-git")
	f.mustRegister(t, b)
	// The repository's host now takes connections and never answers: a
	// call to it would be counted and hang.
	srv.Close()
	host := gitrepo.SilentListener(t, srv.Addr)

	wantError(t, f.issues(t, "issues-git"), http.StatusConflict, "capability issues unavailable: plain Git has no issues")
	if n := host.Connections(); n != 0 {
		t.Errorf("the hub was called: %d connections", n)
	}
}

func TestHubUnreachable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// limit is how long a call that needs a hub may take before it answers
	// 503: the hub's ten seconds and a little.
	const limit = 10500 * time.Millisecond

	t.Run("a parley hub that is down", func(t *testing.T) {
		t.Parallel()
		p := fakeparley.New(t)
		b := parleyBody(t, p, "away")
		three := fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true}
		p.SetPolicy("away", fakeparley.Policy{Revision: 1, Default: three, Rules: []fakeparley.Rule{
			{Name: "docs", Paths: []string{"docs/**"}, Require: three},
		}})
		f.mustRegister(t, b)
		p.SetSync("away", fakeparley.SyncBranch{Name: "main", Result: "diverged"})
		before := f.mustRecheck(t, "away")
		wantState(t, before, "red", "check default_branch failed: main diverged from origin", false)
		newBody := parleyBody(t, p, "away-new")

		p.Stop()
		unreachable := "hub " + p.URL() + " unreachable: "
		for _, call := range []struct {
			name, method, path string
			body               any
		}{
			{"register", http.MethodPost, "/api/v1/workspaces", newBody},
			{"recheck", http.MethodPost, "/api/v1/workspaces/away/recheck", nil},
			{"issues", http.MethodGet, "/api/v1/workspaces/away/issues", nil},
			{"protect", http.MethodPost, "/api/v1/workspaces/away/protected", map[string]any{"glob": "secrets/**", "block": true}},
		} {
			wantPrefix(t, f.s.Do(t, call.method, call.path, f.adminKey, call.body), http.StatusServiceUnavailable, unreachable)
		}

		for _, path := range []string{"/api/v1/workspaces", "/healthz"} {
			if r := f.s.Do(t, http.MethodGet, path, f.memberKey, nil); r.Status != http.StatusOK {
				t.Errorf("GET %s while the hub is down: status %d: %s", path, r.Status, r.Body)
			}
		}
		v := f.workspace(t, "away")
		wantState(t, v, before["state"].(string), before["state_reason"].(string), false)
		want := []protectedPath{{ID: "hub:docs", Glob: "docs/**", Origin: "hub", Rule: "docs"}}
		if got := pathsOf(t, v); !reflect.DeepEqual(got, want) {
			t.Errorf("protected_paths %+v, want the hub rules stored at registration %+v", got, want)
		}
		var rules int
		if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_protected_paths WHERE workspace_id = ?`, v["id"]).Scan(&rules); err != nil {
			t.Fatal(err)
		}
		if rules != 0 {
			t.Errorf("the protect that answered 503 stored %d rules", rules)
		}
		if f.rows(t, "away-new") != 0 {
			t.Errorf("the registration that answered 503 stored the workspace")
		}

		p.SetSync("away")
		p.Start()
		wantState(t, f.mustRecheck(t, "away"), "green", "", false)
	})

	for _, tc := range []struct {
		name  string
		delay time.Duration
		ok    bool
	}{
		{"the hub answers in 9 s", 9 * time.Second, true},
		{"the hub answers in 11 s", 11 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := fakeparley.New(t)
			name := fmt.Sprintf("slow-%d", int(tc.delay/time.Second))
			f.mustRegister(t, parleyBody(t, p, name))
			p.SetDelay(fakeparley.RouteWorkspace, tc.delay)
			start := time.Now()
			r := f.recheck(t, name)
			elapsed := time.Since(start)
			if tc.ok {
				if r.Status != http.StatusOK {
					t.Fatalf("status %d: %s", r.Status, r.Body)
				}
				return
			}
			wantPrefix(t, r, http.StatusServiceUnavailable, "hub "+p.URL()+" unreachable: ")
			if elapsed > limit {
				t.Errorf("the 503 took %v, want at most %v", elapsed, limit)
			}
			wantState(t, f.workspace(t, name), "green", "", false)
		})
	}

	t.Run("a git host that never answers", func(t *testing.T) {
		t.Parallel()
		b, _, srv := gitBody(t, "silent")
		f.mustRegister(t, b)
		srv.Close()
		host := gitrepo.SilentListener(t, srv.Addr)
		start := time.Now()
		r := f.recheck(t, "silent")
		elapsed := time.Since(start)
		wantPrefix(t, r, http.StatusServiceUnavailable, "hub "+srv.RepoURL()+" unreachable: ")
		if elapsed > limit {
			t.Errorf("the 503 took %v, want at most %v", elapsed, limit)
		}
		if host.Connections() == 0 {
			t.Errorf("the recheck never called the git host")
		}
		wantState(t, f.workspace(t, "silent"), "green", "", false)
	})

	t.Run("a github api that is down", func(t *testing.T) {
		t.Parallel()
		g := fakegithub.New(t)
		b, _ := githubBody(t, g, "gh-away")
		f.mustRegister(t, b)
		g.Stop()
		wantPrefix(t, f.recheck(t, "gh-away"), http.StatusServiceUnavailable, "hub "+g.URL()+" unreachable: ")
		wantState(t, f.workspace(t, "gh-away"), "green", "", false)
	})
}

func TestEngineUnreachable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mustRegister(t, parleyBody(t, f.parley, "engine-away"))
	f.parley.SetSync("engine-away", fakeparley.SyncBranch{Name: "main", Result: "diverged"})
	before := f.mustRecheck(t, "engine-away")
	wantState(t, before, "red", "check default_branch failed: main diverged from origin", false)
	// A recheck that ran now would find every check passing.
	f.parley.SetSync("engine-away")
	newBody := parleyBody(t, f.parley, "engine-new")

	count := func() int {
		var n int
		if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_workspaces`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	stored := count()
	f.engine.SetUnreachable(true)
	defer f.engine.SetUnreachable(false)

	const unreachable = "container engine unreachable: "
	wantPrefix(t, f.register(t, newBody), http.StatusServiceUnavailable, unreachable)
	if n := count(); n != stored {
		t.Errorf("%d workspaces stored after the 503 registration, want %d", n, stored)
	}
	wantPrefix(t, f.recheck(t, "engine-away"), http.StatusServiceUnavailable, unreachable)
	wantState(t, f.workspace(t, "engine-away"), "red", before["state_reason"].(string), false)
}

func TestRecheck_RefusesWhenTheSettingsChangedMeanwhile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b, _, _ := gitBody(t, "moving")
	id := f.mustRegister(t, b)["id"].(string)
	if r := f.s.Do(t, http.MethodPatch, "/api/v1/workspaces/"+id, f.adminKey, map[string]any{"health_command": "sleep 1; exit 1"}); r.Status != http.StatusOK {
		t.Fatalf("PATCH: %d %s", r.Status, r.Body)
	}

	done := make(chan *servertest.Response, 1)
	go func() { done <- f.recheck(t, id) }()
	time.Sleep(300 * time.Millisecond)
	// The health command is put right while the recheck runs the old one.
	if r := f.s.Do(t, http.MethodPatch, "/api/v1/workspaces/"+id, f.adminKey, map[string]any{"health_command": "true"}); r.Status != http.StatusOK {
		t.Fatalf("PATCH during the recheck: %d %s", r.Status, r.Body)
	}
	r := <-done
	wantError(t, r, http.StatusConflict, "workspace changed during the recheck; recheck it again")
	if w := f.workspace(t, id); w["state"] != "green" || w["state_reason"] != "" {
		t.Fatalf("the workspace is %v (%v), want it green as before the recheck", w["state"], w["state_reason"])
	}
}
