package hub_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegitlab"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// gitlabHub is the GitLab hub of the fake's project path.
func gitlabHub(f *fakegitlab.Hub, path string) *hub.GitLab {
	return hub.NewGitLab(hub.Spec{Kind: hub.KindGitLab, Repo: path, HubURL: f.APIURL(), Credential: []byte(f.Token())})
}

// gitlabFixture is the fake holding the project grp/app, whose main holds
// README.md, and a GitLab hub of it.
func gitlabFixture(t *testing.T) (*fakegitlab.Hub, *gitrepo.Repo, *hub.GitLab) {
	t.Helper()
	f := fakegitlab.New(t)
	repo := f.AddProject(t, "grp/app")
	repo.Commit(t, "main", map[string]string{"README.md": "# app\n"}, "readme")
	return f, repo, gitlabHub(f, "grp/app")
}

func TestGitLab_Reads(t *testing.T) {
	f, repo, gl := gitlabFixture(t)
	f.AddIssue("grp/app", fakegitlab.Issue{IID: 7, Title: "Fix the thing", Description: "It breaks."})

	t.Run("issue", func(t *testing.T) {
		got, err := gl.Issue(ctx(), 7)
		want := hub.Issue{Number: 7, Title: "Fix the thing", Body: "It breaks.", State: "opened",
			URL: "https://gitlab.example/grp/app/-/issues/7"}
		if err != nil || got != want {
			t.Fatalf("Issue(7) = %+v, %v, want %+v", got, err, want)
		}
		if r := f.RequestsTo(fakegitlab.RouteIssue); len(r) != 1 || r[0].Path != "/api/v4/projects/grp%2Fapp/issues/7" ||
			r[0].Header.Get("Private-Token") != f.Token() {
			t.Fatalf("issue requests %+v", r)
		}
		if _, err := gl.Issue(ctx(), 99); !errors.Is(err, hub.ErrIssueNotFound) {
			t.Fatalf("Issue(99) = %v, want ErrIssueNotFound", err)
		}
	})

	t.Run("branch", func(t *testing.T) {
		repo.Commit(t, "outpost/1", map[string]string{"a.txt": "a\n"}, "a")
		if ok, err := gl.HasBranch(ctx(), "outpost/1"); !ok || err != nil {
			t.Fatalf("HasBranch(outpost/1) = %v, %v, want true", ok, err)
		}
		if ok, err := gl.HasBranch(ctx(), "outpost/2"); ok || err != nil {
			t.Fatalf("HasBranch(outpost/2) = %v, %v, want false", ok, err)
		}
		r := f.RequestsTo(fakegitlab.RouteBranch)
		if len(r) == 0 || r[0].Path != "/api/v4/projects/grp%2Fapp/repository/branches/outpost%2F1" {
			t.Fatalf("branch requests %+v", r)
		}
	})

	t.Run("ref", func(t *testing.T) {
		if sha, err := gl.ResolveRef(ctx(), "", "main"); err != nil || sha != repo.Head("main") {
			t.Fatalf("ResolveRef(main) = %q, %v, want %q", sha, err, repo.Head("main"))
		}
		if _, err := gl.ResolveRef(ctx(), "", "nope"); !errors.Is(err, hub.ErrRefNotFound) {
			t.Fatalf("ResolveRef(nope) = %v, want ErrRefNotFound", err)
		}
	})

	for _, tc := range []struct {
		name     string
		statuses []string
		want     string
	}{
		{"none", nil, hub.CIPending},
		{"created", []string{"success", "created"}, hub.CIPending},
		{"waiting_for_resource", []string{"waiting_for_resource"}, hub.CIPending},
		{"preparing", []string{"preparing"}, hub.CIPending},
		{"pending", []string{"pending", "success"}, hub.CIPending},
		{"running", []string{"running"}, hub.CIPending},
		{"manual", []string{"manual", "success"}, hub.CIPending},
		{"scheduled", []string{"scheduled"}, hub.CIPending},
		{"canceling", []string{"canceling"}, hub.CIPending},
		{"an unknown status beside a failed one", []string{"failed", "brand_new"}, hub.CIPending},
		{"running beside a failed one", []string{"failed", "running"}, hub.CIPending},
		{"failed", []string{"success", "failed"}, hub.CIFailed},
		{"canceled", []string{"success", "canceled"}, hub.CIFailed},
		{"success", []string{"success", "success"}, hub.CIPassed},
		{"success and skipped", []string{"skipped", "success"}, hub.CIPassed},
		{"all skipped", []string{"skipped", "skipped"}, hub.CIFailed},
	} {
		t.Run("ci "+tc.name, func(t *testing.T) {
			sha := repo.Commit(t, "ci", map[string]string{"ci.txt": tc.name}, tc.name)
			var want []hub.CICheck
			for i, s := range tc.statuses {
				name := fmt.Sprintf("job-%d", i)
				f.AddStatus("grp/app", sha, fakegitlab.Status{Name: name, Status: s})
				want = append(want, hub.CICheck{Name: name, Conclusion: s})
			}
			for _, own := range hub.Checks {
				f.AddStatus("grp/app", sha, fakegitlab.Status{Name: own, Status: "failed"})
			}
			got, err := gl.CIStatus(ctx(), hub.CIRef{Ref: "ci", SHA: sha})
			if err != nil || got.State != tc.want || fmt.Sprint(got.Checks) != fmt.Sprint(want) {
				t.Fatalf("CIStatus = %+v, %v, want %s with %+v", got, err, tc.want, want)
			}
		})
	}

	t.Run("ci over pages", func(t *testing.T) {
		f.SetPageSize(3)
		defer f.SetPageSize(0)
		sha := repo.Commit(t, "ci", map[string]string{"ci.txt": "pages"}, "pages")
		for i := range 5 {
			status := "success"
			if i == 4 {
				status = "failed"
			}
			f.AddStatus("grp/app", sha, fakegitlab.Status{Name: fmt.Sprintf("job-%d", i), Status: status})
		}
		got, err := gl.CIStatus(ctx(), hub.CIRef{Ref: "ci", SHA: sha})
		if err != nil || got.State != hub.CIFailed || len(got.Checks) != 5 {
			t.Fatalf("CIStatus over two pages = %+v, %v, want failed with 5 checks", got, err)
		}
		r := f.RequestsTo(fakegitlab.RouteStatuses)
		if last := r[len(r)-1]; !strings.Contains(last.Query, "page=2") {
			t.Fatalf("the second page was not asked: %+v", last)
		}
	})
}

// openMR opens a merge request from a branch holding one commit, as an
// item's change is opened, and answers the change and the branch's head.
func openMR(t *testing.T, f *fakegitlab.Hub, repo *gitrepo.Repo, gl *hub.GitLab, branch string) (hub.Change, string) {
	t.Helper()
	head := repo.Commit(t, branch, map[string]string{branch + ".txt": "x\n"}, "work on "+branch)
	c, err := gl.OpenDraftChange(ctx(), hub.DraftChange{Branch: branch, Base: "main", Title: "Add " + branch, Body: "b"})
	if err != nil {
		t.Fatalf("OpenDraftChange(%s): %v", branch, err)
	}
	return c, head
}

func TestGitLab_MergeRequests(t *testing.T) {
	f, repo, gl := gitlabFixture(t)
	c, head := openMR(t, f, repo, gl, "item-1")
	r := f.RequestsTo(fakegitlab.RouteCreateMR)
	var body map[string]string
	if len(r) != 1 || r[0].Path != "/api/v4/projects/grp%2Fapp/merge_requests" || json.Unmarshal(r[0].Body, &body) != nil ||
		fmt.Sprint(body) != fmt.Sprint(map[string]string{"source_branch": "item-1", "target_branch": "main", "title": "Draft: Add item-1", "description": "b"}) {
		t.Fatalf("merge request creations %+v", r)
	}
	if want := (hub.Change{Number: 1, URL: "https://gitlab.example/grp/app/-/merge_requests/1"}); c != want {
		t.Fatalf("OpenDraftChange = %+v, want %+v", c, want)
	}

	fresh := gitlabHub(f, "grp/app")
	if err := fresh.MarkReady(ctx(), c); err != nil {
		t.Fatal(err)
	}
	var routes []string
	for _, req := range f.Requests()[len(f.Requests())-2:] {
		routes = append(routes, req.Route)
	}
	if fmt.Sprint(routes) != fmt.Sprint([]string{fakegitlab.RouteGetMR, fakegitlab.RouteUpdateMR}) {
		t.Fatalf("MarkReady sent %v, want a read and then an update", routes)
	}
	if u := f.RequestsTo(fakegitlab.RouteUpdateMR); string(u[0].Body) != `{"title":"Add item-1"}` || u[0].Path != "/api/v4/projects/grp%2Fapp/merge_requests/1" {
		t.Fatalf("MarkReady's update %+v", u)
	}
	if mr := f.MergeRequests("grp/app")[0]; mr.Title != "Add item-1" || mr.State != "opened" {
		t.Fatalf("the merge request after MarkReady %+v", mr)
	}

	if v, err := gl.ChangeVersion(ctx(), c.Number, head); v != nil || err != nil {
		t.Fatalf("ChangeVersion = %v, %v, want nil", v, err)
	}
	if _, err := gl.CreateFork(ctx(), "x"); !errors.Is(err, hub.ErrNoForks) {
		t.Fatalf("CreateFork = %v, want ErrNoForks", err)
	}
	if _, err := gl.Revert(ctx(), c.Number); !errors.Is(err, hub.ErrRevertHere) {
		t.Fatalf("Revert = %v, want ErrRevertHere", err)
	}
	if s, err := gl.Sync(ctx(), "main"); err != nil || s != (hub.SyncResult{Default: hub.SyncUpToDate, Tip: repo.Head("main")}) {
		t.Fatalf("Sync(main) = %+v, %v", s, err)
	}
	if s, err := gl.PushDefault(ctx(), "main"); err != nil || s != hub.PushNotNeeded {
		t.Fatalf("PushDefault = %q, %v", s, err)
	}

	if err := gl.AbandonChange(ctx(), c.Number); err != nil {
		t.Fatal(err)
	}
	u := f.RequestsTo(fakegitlab.RouteUpdateMR)
	if last := u[len(u)-1]; string(last.Body) != `{"state_event":"close"}` {
		t.Fatalf("AbandonChange sent %s", last.Body)
	}
	if mr := f.MergeRequests("grp/app")[0]; mr.State != "closed" {
		t.Fatalf("the merge request after AbandonChange %+v", mr)
	}
}

func TestGitLab_ReportCheck(t *testing.T) {
	f, repo, gl := gitlabFixture(t)
	sha := repo.Head("main")
	for _, tc := range []struct {
		status, summary, state, description string
	}{
		{hub.CheckPassed, "gate passed", "success", "gate passed"},
		{hub.CheckFailed, "gate failed", "failed", "gate failed"},
		{hub.CheckPending, "gate running", "pending", "gate running"},
		{hub.CheckPassed, strings.Repeat("a", 140), "success", strings.Repeat("a", 140)},
		{hub.CheckPassed, "b" + strings.Repeat("a", 140), "success", strings.Repeat("a", 140)},
		{hub.CheckPassed, strings.Repeat("c", 160) + strings.Repeat("a", 140), "success", strings.Repeat("a", 140)},
	} {
		if err := gl.ReportCheck(ctx(), hub.Check{SHA: sha, Name: "outpost-gate", Status: tc.status, Summary: tc.summary}); err != nil {
			t.Fatalf("ReportCheck(%s): %v", tc.status, err)
		}
		r := f.RequestsTo(fakegitlab.RouteCreateStatus)
		last := r[len(r)-1]
		var body map[string]string
		if err := json.Unmarshal(last.Body, &body); err != nil || last.Path != "/api/v4/projects/grp%2Fapp/statuses/"+sha ||
			fmt.Sprint(body) != fmt.Sprint(map[string]string{"state": tc.state, "name": "outpost-gate", "description": tc.description}) {
			t.Fatalf("ReportCheck(%s, %d characters) sent %s to %s", tc.status, len(tc.summary), last.Body, last.Path)
		}
	}
}

func TestGitLab_Land(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		f, repo, gl := gitlabFixture(t)
		c, head := openMR(t, f, repo, gl, "item-1")
		if err := gl.MarkReady(ctx(), c); err != nil {
			t.Fatal(err)
		}
		if landed, err := gl.ChangeLanded(ctx(), c.Number); landed != "" || err != nil {
			t.Fatalf("ChangeLanded before the merge = %q, %v", landed, err)
		}
		landed, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head, Branch: "item-1"})
		if err != nil || landed.SHA == "" || landed.SHA != repo.Head("main") {
			t.Fatalf("Land = %+v, %v, want main's new head %s", landed, err, repo.Head("main"))
		}
		r := f.RequestsTo(fakegitlab.RouteMergeMR)
		if len(r) != 1 || r[0].Path != "/api/v4/projects/grp%2Fapp/merge_requests/1/merge" ||
			string(r[0].Body) != `{"sha":"`+head+`","should_remove_source_branch":false}` {
			t.Fatalf("merges %+v", r)
		}
		if got, err := gl.ChangeLanded(ctx(), c.Number); got != landed.SHA || err != nil {
			t.Fatalf("ChangeLanded after the merge = %q, %v, want %s", got, err, landed.SHA)
		}
	})

	for _, tc := range []struct {
		name     string
		status   int
		body     string
		conflict bool
		blocked  string
	}{
		{name: "422", status: 422, body: `{"message":"Branch cannot be merged"}`, conflict: true},
		{name: "406", status: 406, body: `{"message":"Branch cannot be merged"}`, conflict: true},
		{name: "409", status: 409, body: `{"message":"SHA does not match HEAD of source branch"}`, conflict: true},
		{name: "401", status: 401, body: `{"message":"401 Unauthorized"}`, blocked: "hub answered 401: 401 Unauthorized"},
		{name: "403", status: 403, body: `{"message":"403 Forbidden"}`, blocked: "hub answered 403: 403 Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, repo, gl := gitlabFixture(t)
			c, head := openMR(t, f, repo, gl, "item-1")
			f.SetAnswer(fakegitlab.RouteMergeMR, tc.status, tc.body, "application/json")
			_, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head})
			switch {
			case tc.conflict && !errors.Is(err, hub.ErrConflict):
				t.Fatalf("Land answered %d: %v, want ErrConflict", tc.status, err)
			case tc.blocked != "" && (!errors.Is(err, hub.ErrPolicyBlocked) || err.Error() != tc.blocked):
				t.Fatalf("Land answered %d: %v, want ErrPolicyBlocked %q", tc.status, err, tc.blocked)
			}
		})
	}

	for _, tc := range []struct {
		mergeStatus string
		conflict    bool
	}{{"conflict", true}, {"need_rebase", true}, {"not_approved", false}, {"discussions_not_resolved", false}} {
		t.Run("405 "+tc.mergeStatus, func(t *testing.T) {
			f, repo, gl := gitlabFixture(t)
			c, head := openMR(t, f, repo, gl, "item-1")
			if err := gl.MarkReady(ctx(), c); err != nil {
				t.Fatal(err)
			}
			f.SetMergeStatus("grp/app", c.Number, tc.mergeStatus)
			_, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head})
			if tc.conflict && !errors.Is(err, hub.ErrConflict) {
				t.Fatalf("Land of a merge request %s: %v, want ErrConflict", tc.mergeStatus, err)
			}
			if !tc.conflict && (!errors.Is(err, hub.ErrPolicyBlocked) || err.Error() != "hub answered 405: 405 Method Not Allowed") {
				t.Fatalf("Land of a merge request %s: %v, want ErrPolicyBlocked", tc.mergeStatus, err)
			}
		})
	}

	for _, mergeStatus := range []string{"ci_still_running", "ci_must_pass"} {
		t.Run("405 "+mergeStatus+" then mergeable", func(t *testing.T) {
			f, repo, gl := gitlabFixture(t)
			gl.SetLandWait(10*time.Millisecond, 100*time.Millisecond)
			c, head := openMR(t, f, repo, gl, "item-1")
			if err := gl.MarkReady(ctx(), c); err != nil {
				t.Fatal(err)
			}
			f.SetMergeStatus("grp/app", c.Number, mergeStatus)
			time.AfterFunc(50*time.Millisecond, func() { f.SetMergeStatus("grp/app", c.Number, "mergeable") })
			landed, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head})
			if err != nil || landed.SHA != repo.Head("main") {
				t.Fatalf("Land once the pipeline passed = %+v, %v", landed, err)
			}
		})
		t.Run("405 "+mergeStatus+" for good", func(t *testing.T) {
			f, repo, gl := gitlabFixture(t)
			gl.SetLandWait(10*time.Millisecond, 100*time.Millisecond)
			c, head := openMR(t, f, repo, gl, "item-1")
			if err := gl.MarkReady(ctx(), c); err != nil {
				t.Fatal(err)
			}
			f.SetMergeStatus("grp/app", c.Number, mergeStatus)
			start := time.Now()
			_, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head})
			if err == nil || err.Error() != "pipeline still running" || time.Since(start) < 100*time.Millisecond {
				t.Fatalf("Land while the pipeline runs = %v after %s, want 'pipeline still running' after 100ms", err, time.Since(start))
			}
			if errors.Is(err, hub.ErrConflict) || errors.Is(err, hub.ErrPolicyBlocked) {
				t.Fatalf("a pipeline still running is %v", err)
			}
		})
	}

	t.Run("no merge commit", func(t *testing.T) {
		f, repo, gl := gitlabFixture(t)
		f.SetMergeMethod("grp/app", "ff")
		c, head := openMR(t, f, repo, gl, "item-1")
		if err := gl.MarkReady(ctx(), c); err != nil {
			t.Fatal(err)
		}
		if _, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head}); err == nil || err.Error() != "GitLab did not merge with a merge commit" {
			t.Fatalf("Land without a merge commit = %v", err)
		}
	})
}
