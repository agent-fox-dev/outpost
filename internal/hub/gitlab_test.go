package hub_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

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
