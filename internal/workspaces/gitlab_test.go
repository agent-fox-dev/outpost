package workspaces_test

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegitlab"
)

const (
	gitlabAdvice  = "turn on 'Pipelines must succeed' in the project's merge request settings"
	noMergeCommit = "GitLab project must use merge commits"
)

// gitlabBody adds the project grp/<name> to the fake, its main holding
// README.md, with the token tok, and returns a registration body for it.
func gitlabBody(t *testing.T, g *fakegitlab.Hub, name string) map[string]any {
	t.Helper()
	g.SetToken("tok")
	path := "grp/" + name
	repo := g.AddProject(t, path)
	repo.Commit(t, "main", map[string]string{"README.md": "# " + name + "\n"}, "readme")
	b := baseBody(name, "gitlab", path)
	b["hub_url"] = g.APIURL()
	b["credential"] = "tok"
	return b
}

func TestRegister_GitLab(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := fakegitlab.New(t)

	v := f.mustRegister(t, gitlabBody(t, g, "gl"))
	if v["hub"] != "gitlab" || v["state"] != "green" || v["guarantee"] != "people with admin rights can bypass it" ||
		v["items_allowed"] != false || v["items_reason"] != weakReason || v["weak_policy"] != false || v["policy_advice"] != gitlabAdvice ||
		v["hub_url"] != g.APIURL() {
		t.Fatalf("the view %v", v)
	}
	if got := strs(t, v["required_checks"]); !slices.Equal(got, outpostChecks) {
		t.Fatalf("required_checks %v, want %v", got, outpostChecks)
	}
	caps := v["capabilities"].(map[string]any)
	forks := caps["forks"].(map[string]any)
	if caps["issues"].(map[string]any)["available"] != true || caps["ci"].(map[string]any)["available"] != true ||
		forks["available"] != false || forks["reason"] != "this hub has no forks; task branches are used" {
		t.Fatalf("capabilities %v", caps)
	}
	project := g.RequestsTo(fakegitlab.RouteProject)
	if len(project) == 0 || project[0].Path != "/api/v4/projects/grp%2Fgl" || project[0].Header.Get("Private-Token") != "tok" {
		t.Fatalf("project requests %+v", project)
	}
	if b := g.RequestsTo(fakegitlab.RouteBranch); len(b) == 0 || b[0].Path != "/api/v4/projects/grp%2Fgl/repository/branches/main" {
		t.Fatalf("branch requests %+v", b)
	}
	runs := f.runs(imageOf("gl"))
	if len(runs) == 0 {
		t.Fatal("the health check ran no container")
	}
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:tok"))
	if runs[0].Env["GIT_CONFIG_VALUE_0"] != header || runs[0].Env["GIT_CONFIG_KEY_0"] != "http.extraHeader" {
		t.Fatalf("the clone's env %v, want the header %q", runs[0].Env, header)
	}

	g.AddIssue("grp/gl", fakegitlab.Issue{IID: 3, Title: "three"})
	g.AddIssue("grp/gl", fakegitlab.Issue{IID: 1, Title: "one"})
	g.AddIssue("grp/gl", fakegitlab.Issue{IID: 2, Title: "closed", State: "closed"})
	r := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/gl/issues", f.adminKey, nil)
	if r.Status != http.StatusOK || !strings.Contains(string(r.Body), `"number":1`) || !strings.Contains(string(r.Body), `"number":3`) ||
		strings.Contains(string(r.Body), `"closed"`) || strings.Index(string(r.Body), `"number":1`) > strings.Index(string(r.Body), `"number":3`) {
		t.Fatalf("the issues: %d %s", r.Status, r.Body)
	}

	t.Run("weak policy accepted", func(t *testing.T) {
		b := gitlabBody(t, g, "gl2")
		b["accept_weak_policy"] = true
		v := f.mustRegister(t, b)
		if v["items_allowed"] != true || v["weak_policy"] != true || v["items_reason"] != acceptedReason {
			t.Fatalf("the view %v", v)
		}
		if !audited(t, f, v["id"].(string)) {
			t.Fatalf("no %s audit entry", weakAction)
		}
	})

	t.Run("no merge commits", func(t *testing.T) {
		b := gitlabBody(t, g, "gl3")
		g.SetMergeMethod("grp/gl3", "ff")
		v := f.mustRegister(t, b)
		if v["items_allowed"] != false || v["items_reason"] != noMergeCommit || v["weak_policy"] != false {
			t.Fatalf("the view %v", v)
		}
		b = gitlabBody(t, g, "gl4")
		g.SetMergeMethod("grp/gl4", "rebase_merge")
		b["accept_weak_policy"] = true
		v = f.mustRegister(t, b)
		if v["items_allowed"] != false || v["items_reason"] != noMergeCommit || v["weak_policy"] != true || !audited(t, f, v["id"].(string)) {
			t.Fatalf("the view %v", v)
		}
	})

	t.Run("clone URL differs", func(t *testing.T) {
		b := gitlabBody(t, g, "gl5")
		g.SetCloneURL("grp/gl5", "https://elsewhere.example/grp/gl5.git")
		wantError(t, f.register(t, b), http.StatusBadRequest,
			"GitLab clone URL https://elsewhere.example/grp/gl5.git differs from "+g.URL()+"/grp/gl5.git; set hub_url to the instance's /api/v4")
		if n := f.rows(t, "gl5"); n != 0 {
			t.Fatalf("%d workspaces stored", n)
		}
	})

	t.Run("other hubs give no advice", func(t *testing.T) {
		b, _ := githubBody(t, f.github, "gh-advice")
		if v := f.mustRegister(t, b); v["policy_advice"] != "" {
			t.Fatalf("a GitHub workspace's policy_advice %q", v["policy_advice"])
		}
	})
}

// audited reports whether the workspace id has the weak policy's audit
// entry.
func audited(t *testing.T, f *fixture, id string) bool {
	t.Helper()
	for _, e := range f.auditOf(t, id) {
		if e.Action == weakAction {
			return true
		}
	}
	return false
}

func TestRegister_GitLabDefaultURL(t *testing.T) {
	t.Parallel()
	g := fakegitlab.New(t)
	var mu sync.Mutex
	var got []hub.Spec
	s := servertest.New(t, servertest.WithOpenHub(func(spec hub.Spec) (hub.Hub, error) {
		mu.Lock()
		got = append(got, spec)
		mu.Unlock()
		spec.HubURL = g.APIURL()
		return hub.Open(spec)
	}))
	_, key := s.AdminKey(t)
	b := gitlabBody(t, g, "dflt")
	delete(b, "hub_url")
	r := s.Do(t, http.MethodPost, "/api/v1/workspaces", key, b)
	var v map[string]any
	if r.Status != http.StatusCreated {
		t.Fatalf("registering without hub_url: %d %s", r.Status, r.Body)
	}
	r.JSON(t, &v)
	if v["hub_url"] != hub.DefaultGitLabURL {
		t.Fatalf("hub_url %v, want %s", v["hub_url"], hub.DefaultGitLabURL)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 || got[0].HubURL != hub.DefaultGitLabURL || got[0].Kind != hub.KindGitLab {
		t.Fatalf("the hub was opened with %+v", got)
	}
}

func TestRegister_GitLabFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	type row struct {
		name   string
		setup  func(g *fakegitlab.Hub, b map[string]any)
		status int
		msg    string
		// later is the request of a check after the failing one, which the
		// fake must not see; "" when none is asked.
		later  string
		noRuns bool
	}
	rows := []row{
		{name: "401", setup: func(g *fakegitlab.Hub, _ map[string]any) {
			g.SetError(fakegitlab.RouteProject, 401, "401 Unauthorized")
		},
			msg: "check reachable failed: hub answered 401: 401 Unauthorized", later: fakegitlab.RouteBranch, noRuns: true},
		{name: "404", setup: func(_ *fakegitlab.Hub, b map[string]any) { b["repo"] = "grp/missing" },
			msg: "check reachable failed: hub answered 404: 404 Project Not Found", later: fakegitlab.RouteBranch, noRuns: true},
		{name: "oauth error_description", setup: func(g *fakegitlab.Hub, _ map[string]any) {
			g.SetAnswer(fakegitlab.RouteProject, 401, `{"error":"invalid_token","error_description":"Token was revoked"}`, "application/json")
		}, msg: "check reachable failed: hub answered 401: Token was revoked", later: fakegitlab.RouteBranch, noRuns: true},
		{name: "oauth error", setup: func(g *fakegitlab.Hub, _ map[string]any) {
			g.SetAnswer(fakegitlab.RouteProject, 401, `{"error":"invalid_token"}`, "application/json")
		}, msg: "check reachable failed: hub answered 401: invalid_token", later: fakegitlab.RouteBranch, noRuns: true},
		{name: "no main", setup: func(g *fakegitlab.Hub, _ map[string]any) {
			g.SetError(fakegitlab.RouteBranch, 404, "404 Branch Not Found")
		}, msg: "check default_branch failed: branch main not found", noRuns: true},
		{name: "no credential", setup: func(_ *fakegitlab.Hub, b map[string]any) { delete(b, "credential") }, msg: "credential is required for gitlab"},
		{name: "adopt_policy", setup: func(_ *fakegitlab.Hub, b map[string]any) { b["adopt_policy"] = true }, msg: "adopt_policy applies to parley"},
		{name: "credential_user", setup: func(_ *fakegitlab.Hub, b map[string]any) { b["credential_user"] = "me" }, msg: "credential_user applies to git"},
	}
	for i, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := fakegitlab.New(t)
			name := "glf-" + string(rune('a'+i))
			b := gitlabBody(t, g, name)
			tc.setup(g, b)
			wantError(t, f.register(t, b), http.StatusBadRequest, tc.msg)
			if n := f.rows(t, name); n != 0 {
				t.Fatalf("%d workspaces stored", n)
			}
			if tc.later != "" && len(g.RequestsTo(tc.later)) != 0 {
				t.Fatalf("a later check asked %s", tc.later)
			}
			if tc.noRuns && len(f.runs(imageOf(name))) != 0 {
				t.Fatalf("the engine ran %+v", f.runs(imageOf(name)))
			}
		})
	}

	t.Run("accept_weak_policy elsewhere", func(t *testing.T) {
		t.Parallel()
		b := parleyBody(t, f.parley, "weak-parley")
		b["accept_weak_policy"] = true
		wantError(t, f.register(t, b), http.StatusBadRequest, "accept_weak_policy applies to github and gitlab")
		gb, _, _ := gitBody(t, "weak-git")
		gb["accept_weak_policy"] = true
		wantError(t, f.register(t, gb), http.StatusBadRequest, "accept_weak_policy applies to github and gitlab")
	})
	t.Run("hub_url on git", func(t *testing.T) {
		t.Parallel()
		gb, _, _ := gitBody(t, "url-git")
		gb["hub_url"] = "https://example.com"
		wantError(t, f.register(t, gb), http.StatusBadRequest, "hub_url applies to parley, github and gitlab")
	})
	t.Run("hub svn", func(t *testing.T) {
		t.Parallel()
		b := baseBody("svn", "svn", "x")
		wantError(t, f.register(t, b), http.StatusBadRequest, "hub must be parley, github, gitlab or git")
	})
}

func TestRecheck_GitLab(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := fakegitlab.New(t)
	b := gitlabBody(t, g, "rgl")
	b["accept_weak_policy"] = true
	f.mustRegister(t, b)
	view := func() map[string]any {
		r := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/rgl", f.adminKey, nil)
		var v map[string]any
		r.JSON(t, &v)
		return v
	}

	if r := f.recheck(t, "rgl"); r.Status != http.StatusOK {
		t.Fatalf("recheck: %d %s", r.Status, r.Body)
	}
	if v := view(); v["state"] != "green" || v["items_allowed"] != true {
		t.Fatalf("after a recheck %v", v)
	}
	g.SetError(fakegitlab.RouteProject, 401, "401 Unauthorized")
	f.recheck(t, "rgl")
	if v := view(); v["state"] != "red" || v["state_reason"] != "check reachable failed: hub answered 401: 401 Unauthorized" {
		t.Fatalf("after a refused recheck %v", v)
	}
	g.SetError(fakegitlab.RouteProject, 0, "")
	f.recheck(t, "rgl")
	if v := view(); v["state"] != "green" || v["items_allowed"] != true {
		t.Fatalf("after the hub answered again %v", v)
	}

	g.SetMergeMethod("grp/rgl", "ff")
	f.recheck(t, "rgl")
	if v := view(); v["items_allowed"] != false || v["items_reason"] != noMergeCommit || v["weak_policy"] != true {
		t.Fatalf("after merge_method ff %v", v)
	}

	b2 := gitlabBody(t, g, "rgl2")
	f.mustRegister(t, b2)
	f.recheck(t, "rgl2")
	r := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/rgl2", f.adminKey, nil)
	var v map[string]any
	r.JSON(t, &v)
	if v["items_allowed"] != false || v["weak_policy"] != false {
		t.Fatalf("a recheck allowed items without the weak policy: %v", v)
	}
}
