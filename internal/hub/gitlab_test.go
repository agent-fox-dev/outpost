package hub_test

import (
	"encoding/json"
	"errors"
	goflag "flag"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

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
	t.Parallel()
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
		if got := f.RequestsTo(fakegitlab.RouteCommit); len(got) == 0 || got[0].Path != "/api/v4/projects/grp%2Fapp/repository/commits/main" {
			t.Fatalf("ResolveRef's requests %+v, want GET .../repository/commits/main", got)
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
		// The merge request merged all the same: its head, which a
		// fast-forward makes the target's, is what landed.
		if sha, err := gl.ChangeLanded(ctx(), c.Number); err != nil || sha != head {
			t.Fatalf("ChangeLanded after a fast-forward = %q, %v, want the head %s", sha, err, head)
		}
	})
}

func TestGitLab_Issues(t *testing.T) {
	t.Parallel()
	f, _, gl := gitlabFixture(t)
	f.AddIssue("grp/app", fakegitlab.Issue{IID: 7, Title: "Fix the thing"})
	if err := gl.CommentIssue(ctx(), 7, "Outpost item 1 plans this: change 3"); err != nil {
		t.Fatal(err)
	}
	r := f.RequestsTo(fakegitlab.RouteCreateNote)
	if len(r) != 1 || r[0].Path != "/api/v4/projects/grp%2Fapp/issues/7/notes" || string(r[0].Body) != `{"body":"Outpost item 1 plans this: change 3"}` {
		t.Fatalf("notes %+v", r)
	}

	n := len(f.Requests())
	if err := gl.CloseIssue(ctx(), 7, "Done in change 3, commit abc1234"); err != nil {
		t.Fatal(err)
	}
	sent := f.Requests()[n:]
	if len(sent) != 2 || sent[0].Route != fakegitlab.RouteCreateNote || string(sent[0].Body) != `{"body":"Done in change 3, commit abc1234"}` ||
		sent[1].Route != fakegitlab.RouteUpdateIssue || sent[1].Path != "/api/v4/projects/grp%2Fapp/issues/7" || string(sent[1].Body) != `{"state_event":"close"}` {
		t.Fatalf("CloseIssue sent %+v, want the note and then the close", sent)
	}
	if is, _ := f.Issue("grp/app", 7); is.State != "closed" || len(is.Notes) != 2 {
		t.Fatalf("issue 7 after the close %+v", is)
	}

	n = len(f.Requests())
	if err := gl.CloseIssue(ctx(), 7, ""); err != nil {
		t.Fatal(err)
	}
	if sent := f.Requests()[n:]; len(sent) != 1 || sent[0].Route != fakegitlab.RouteUpdateIssue {
		t.Fatalf("CloseIssue without a comment sent %+v, want the close alone", sent)
	}

	f.AddIssue("grp/app", fakegitlab.Issue{IID: 8, Title: "Another"})
	f.SetError(fakegitlab.RouteUpdateIssue, 500, "boom")
	if err := gl.CloseIssue(ctx(), 8, "Done"); err == nil || err.Error() != "hub answered 500: boom" {
		t.Fatalf("CloseIssue of a failing close = %v", err)
	}
	if is, _ := f.Issue("grp/app", 8); len(is.Notes) != 1 || is.State != "opened" {
		t.Fatalf("issue 8 after a failed close %+v, want its note and still opened", is)
	}
}

func TestGitLab_Errors(t *testing.T) {
	t.Parallel()
	type call struct {
		name string
		do   func(*testing.T, *fakegitlab.Hub, *gitrepo.Repo, *hub.GitLab) error
		// route is the call's request the rows act on.
		route string
	}
	calls := []call{
		{"Reachable", func(_ *testing.T, _ *fakegitlab.Hub, _ *gitrepo.Repo, gl *hub.GitLab) error {
			return gl.Reachable(ctx())
		}, fakegitlab.RouteProject},
		{"Land", nil, fakegitlab.RouteMergeMR},
	}
	// Land runs on a ready merge request, opened before the row's answer
	// is set.
	land := func(t *testing.T, f *fakegitlab.Hub, repo *gitrepo.Repo, gl *hub.GitLab) (func() error, error) {
		c, head := openMR(t, f, repo, gl, "item-1")
		if err := gl.MarkReady(ctx(), c); err != nil {
			return nil, err
		}
		return func() error { _, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head}); return err }, nil
	}

	type row struct {
		name    string
		setup   func(f *fakegitlab.Hub, route string)
		want    string // the error's text; "" for success
		unreach bool
		blocked bool // through Land also ErrPolicyBlocked
		within  time.Duration
	}
	rows := []row{
		{name: "stopped", setup: func(f *fakegitlab.Hub, _ string) { f.Stop() }, unreach: true},
		{name: "past the deadline", setup: func(f *fakegitlab.Hub, route string) { f.SetDelay(route, 10300*time.Millisecond) },
			unreach: true, within: 10400 * time.Millisecond},
		{name: "under the deadline", setup: func(f *fakegitlab.Hub, route string) { f.SetDelay(route, 9800*time.Millisecond) }},
		{name: "500", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 500, `{"message":"boom"}`, "application/json")
		},
			want: "hub answered 500: boom"},
		{name: "object message", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 403, `{"message":{"title":["is too long","is invalid"],"base":["denied"]}}`, "application/json")
		}, want: "hub answered 403: base: denied; title: is too long, is invalid", blocked: true},
		{name: "array message", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 400, `{"message":["a","b"]}`, "application/json")
		}, want: "hub answered 400: a; b"},
		{name: "oauth error_description", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 400, `{"error":"invalid_token","error_description":"Token was revoked"}`, "application/json")
		}, want: "hub answered 400: Token was revoked"},
		{name: "oauth error", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 400, `{"error":"invalid_token"}`, "application/json")
		}, want: "hub answered 400: invalid_token"},
		{name: "html", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 502, "  <html><body><h1>502 Bad Gateway</h1></body></html>\n", "text/html")
		}, want: "hub answered 502: <html><body><h1>502 Bad Gateway</h1></body></html>"},
		{name: "long html", setup: func(f *fakegitlab.Hub, route string) {
			f.SetAnswer(route, 502, "\n  <p>"+strings.Repeat("é", 150)+"</p>\n<p>second line</p>\n", "text/html")
		}, want: "hub answered 502: <p>" + strings.Repeat("é", 98) + "…"},
		{name: "empty", setup: func(f *fakegitlab.Hub, route string) { f.SetAnswer(route, 503, "", "") },
			want: "hub answered 503: Service Unavailable"},
	}
	for _, c := range calls {
		for _, r := range rows {
			t.Run(c.name+" "+r.name, func(t *testing.T) {
				t.Parallel()
				f, repo, gl := gitlabFixture(t)
				do := func() error { return c.do(t, f, repo, gl) }
				if c.name == "Land" {
					var err error
					if do, err = land(t, f, repo, gl); err != nil {
						t.Fatal(err)
					}
				}
				r.setup(f, c.route)
				start := time.Now()
				err := do()
				took := time.Since(start)
				switch {
				case r.unreach:
					if !errors.Is(err, hub.ErrUnreachable) {
						t.Fatalf("error %v, want ErrUnreachable", err)
					}
					if r.within > 0 && took > r.within {
						t.Fatalf("ErrUnreachable after %s, want within %s", took, r.within)
					}
				case r.want == "":
					if err != nil {
						t.Fatalf("a call answered under the deadline failed: %v", err)
					}
				default:
					if err == nil || err.Error() != r.want {
						t.Fatalf("error %v, want %q", err, r.want)
					}
					if r.blocked && c.name == "Land" && !errors.Is(err, hub.ErrPolicyBlocked) {
						t.Fatalf("Land's %v does not wrap ErrPolicyBlocked", err)
					}
				}
			})
		}
	}
}

// fewChecks lowers rapid's number of checks to n for the test, which must
// not run in parallel with another property: every check makes a project.
func fewChecks(t *testing.T, n int) {
	t.Helper()
	fl := goflag.Lookup("rapid.checks")
	if fl == nil {
		return
	}
	old := fl.Value.String()
	if cur, err := strconv.Atoi(old); err == nil && cur <= n {
		return
	}
	if err := fl.Value.Set(strconv.Itoa(n)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fl.Value.Set(old) })
}

// TestGitLab_ProjectPathAndPages runs serially: fewChecks sets rapid's
// flag for the package.
func TestGitLab_ProjectPathAndPages(t *testing.T) {
	fewChecks(t, 20)
	segment := rapid.StringMatching(`[a-z][a-z0-9._-]{0,10}`)
	rapid.Check(t, func(rt *rapid.T) {
		f := fakegitlab.New(t)
		defer f.Stop()
		parts := rapid.SliceOfN(segment, 2, 4).Draw(rt, "segments")
		path := strings.Join(parts, "/")
		open := rapid.IntRange(0, 500).Draw(rt, "open")
		closed := rapid.IntRange(0, 30).Draw(rt, "closed")
		iids := rapid.Permutation(func() []int64 {
			out := make([]int64, open+closed)
			for i := range out {
				out[i] = int64(i + 1)
			}
			return out
		}()).Draw(rt, "iids")

		repo := f.AddProject(t, path)
		repo.Commit(t, "main", map[string]string{"README.md": "# x\n"}, "readme")
		head := repo.Commit(t, "outpost/1", map[string]string{"a.txt": "a\n"}, "a")
		var want []hub.Issue
		for i, iid := range iids {
			is := fakegitlab.Issue{IID: iid, Title: fmt.Sprintf("issue %d", iid)}
			if i >= open {
				is.State = "closed"
			} else {
				want = append(want, hub.Issue{Number: iid, Title: is.Title, URL: fmt.Sprintf("https://gitlab.example/%s/-/issues/%d", path, iid)})
			}
			f.AddIssue(path, is)
		}
		slices.SortFunc(want, func(a, b hub.Issue) int { return int(a.Number - b.Number) })
		first := len(f.Requests())
		gl := gitlabHub(f, path)

		must := func(what string, err error) {
			if err != nil {
				rt.Fatalf("%s on %s: %v", what, path, err)
			}
		}
		must("Reachable", gl.Reachable(ctx()))
		_, err := gl.Policy(ctx())
		must("Policy", err)
		must("FollowsOrigin(main)", gl.FollowsOrigin(ctx(), "main"))
		got, err := gl.Issues(ctx())
		must("Issues", err)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			rt.Fatalf("Issues of %d open and %d closed answered %d issues, want the %d open in iid order", open, closed, len(got), len(want))
		}
		if open > 0 {
			_, err = gl.Issue(ctx(), want[0].Number)
			must("Issue", err)
		}
		_, err = gl.HasBranch(ctx(), "outpost/1")
		must("HasBranch", err)
		if err := gl.FollowsOrigin(ctx(), "release/1"); err == nil || err.Error() != "branch release/1 not found" {
			rt.Fatalf("FollowsOrigin(release/1) = %v", err)
		}
		_, err = gl.ResolveRef(ctx(), "", "outpost/1")
		must("ResolveRef", err)
		_, err = gl.CIStatus(ctx(), hub.CIRef{Ref: "outpost/1", SHA: head})
		must("CIStatus", err)
		c, err := gl.OpenDraftChange(ctx(), hub.DraftChange{Branch: "outpost/1", Base: "main", Title: "x"})
		must("OpenDraftChange", err)
		must("MarkReady", gl.MarkReady(ctx(), c))
		must("ReportCheck", gl.ReportCheck(ctx(), hub.Check{SHA: head, Name: "outpost-gate", Status: hub.CheckPassed}))
		_, err = gl.Land(ctx(), hub.Land{Change: c.Number, SHA: head})
		must("Land", err)
		must("AbandonChange", gl.AbandonChange(ctx(), c.Number))
		if open > 0 {
			must("CommentIssue", gl.CommentIssue(ctx(), int(want[0].Number), "note"))
			must("CloseIssue", gl.CloseIssue(ctx(), int(want[0].Number), "done"))
		}

		prefix := "/api/v4/projects/" + strings.ReplaceAll(path, "/", "%2F")
		pages := 0
		for _, r := range f.Requests()[first:] {
			if !strings.HasPrefix(r.Path, prefix+"/") && r.Path != prefix {
				rt.Fatalf("request %s %s does not address %s as one segment %s", r.Method, r.Path, path, prefix)
			}
			if strings.Contains(r.Path, "/outpost/1") || strings.Contains(r.Path, "/release/1") {
				rt.Fatalf("request %s left a branch's slash unencoded", r.Path)
			}
			if r.Route == fakegitlab.RouteIssues {
				pages++
				if q, _ := url.ParseQuery(r.Query); q.Get("state") != "opened" {
					rt.Fatalf("Issues asked %q, want state=opened", r.Query)
				}
			}
		}
		if wantPages := max(1, (open+99)/100); pages != wantPages {
			rt.Fatalf("Issues read %d pages of %d open issues, want %d", pages, open, wantPages)
		}
	})
}
