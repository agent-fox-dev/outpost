//go:build gitlab_live

package hub_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/hub"
)

// liveGitLab is a real project's API, for holding the stand-in's answers
// to GitLab's. It needs OUTPOST_GITLAB_TEST_PROJECT (group/project) and
// OUTPOST_GITLAB_TEST_TOKEN (a token with the api scope), and takes
// OUTPOST_GITLAB_TEST_URL (the /api/v4 URL, gitlab.com's by default).
type liveGitLab struct {
	t       *testing.T
	base    string
	project string
	token   string
}

func newLiveGitLab(t *testing.T) *liveGitLab {
	project, token := os.Getenv("OUTPOST_GITLAB_TEST_PROJECT"), os.Getenv("OUTPOST_GITLAB_TEST_TOKEN")
	if project == "" || token == "" {
		t.Skip("OUTPOST_GITLAB_TEST_PROJECT and OUTPOST_GITLAB_TEST_TOKEN are not set")
	}
	base := os.Getenv("OUTPOST_GITLAB_TEST_URL")
	if base == "" {
		base = hub.DefaultGitLabURL
	}
	return &liveGitLab{t: t, base: strings.TrimRight(base, "/"), project: project, token: token}
}

// api sends one request to the project's API and decodes its answer.
func (l *liveGitLab) api(method, path string, body, out any) int {
	l.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, l.base+"/projects/"+url.PathEscape(l.project)+path, rd)
	if err != nil {
		l.t.Fatal(err)
	}
	req.Header.Set("Private-Token", l.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

// branch creates the branch from main with the file path holding text.
func (l *liveGitLab) branch(name, path, text string) string {
	l.t.Helper()
	var commit struct {
		ID string `json:"id"`
	}
	status := l.api(http.MethodPost, "/repository/commits", map[string]any{
		"branch": name, "start_branch": "main", "commit_message": "outpost live test " + name,
		"actions": []map[string]string{{"action": "create", "file_path": path, "content": text}},
	}, &commit)
	if status != http.StatusCreated {
		l.t.Fatalf("creating the branch %s answered %d", name, status)
	}
	l.t.Cleanup(func() { l.api(http.MethodDelete, "/repository/branches/"+url.PathEscape(name), nil, nil) })
	return commit.ID
}

func TestGitLabLive(t *testing.T) {
	l := newLiveGitLab(t)
	gl := hub.NewGitLab(hub.Spec{Kind: hub.KindGitLab, Repo: l.project, HubURL: l.base, Credential: []byte(l.token)})
	stamp := fmt.Sprintf("%d", time.Now().UnixNano())

	t.Run("reads", func(t *testing.T) {
		if err := gl.Reachable(ctx()); err != nil {
			t.Fatal(err)
		}
		if err := gl.FollowsOrigin(ctx(), "main"); err != nil {
			t.Fatal(err)
		}
		if _, err := gl.Issues(ctx()); err != nil {
			t.Fatal(err)
		}
		if _, err := gl.Issue(ctx(), 1<<30); !errors.Is(err, hub.ErrIssueNotFound) {
			t.Fatalf("Issue of an unknown iid = %v, want ErrIssueNotFound", err)
		}
		if _, err := gl.ResolveRef(ctx(), "", "no-such-ref-"+stamp); !errors.Is(err, hub.ErrRefNotFound) {
			t.Fatalf("ResolveRef of an unknown ref = %v, want ErrRefNotFound", err)
		}
		if ok, err := gl.HasBranch(ctx(), "outpost/"+stamp); ok || err != nil {
			t.Fatalf("HasBranch of an unknown branch = %v, %v", ok, err)
		}
	})

	t.Run("merge request, statuses and a conflicting merge", func(t *testing.T) {
		branch := "outpost/live-" + stamp
		head := l.branch(branch, "live-"+stamp+".txt", "one\n")
		c, err := gl.OpenDraftChange(ctx(), hub.DraftChange{Branch: branch, Base: "main", Title: "live " + stamp, Body: "b"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = gl.AbandonChange(ctx(), c.Number) })
		if err := gl.MarkReady(ctx(), c); err != nil {
			t.Fatal(err)
		}
		var mr struct {
			Title string `json:"title"`
			Draft bool   `json:"draft"`
		}
		l.api(http.MethodGet, fmt.Sprintf("/merge_requests/%d", c.Number), nil, &mr)
		if mr.Draft || mr.Title != "live "+stamp {
			t.Fatalf("the merge request after MarkReady %+v", mr)
		}
		for _, status := range []string{hub.CheckPending, hub.CheckPassed} {
			if err := gl.ReportCheck(ctx(), hub.Check{SHA: head, Name: "outpost-gate", Status: status, Summary: strings.Repeat("x", 300)}); err != nil {
				t.Fatalf("ReportCheck(%s): %v", status, err)
			}
		}
		if res, err := gl.CIStatus(ctx(), hub.CIRef{Ref: branch, SHA: head}); err != nil {
			t.Fatal(err)
		} else {
			for _, check := range res.Checks {
				if check.Name == "outpost-gate" {
					t.Fatalf("CIStatus kept Outpost's own status: %+v", res)
				}
			}
		}
		// A merge at a sha that is not the head is refused as a conflict.
		if _, err := gl.Land(ctx(), hub.Land{Change: c.Number, SHA: strings.Repeat("0", 40)}); !errors.Is(err, hub.ErrConflict) {
			t.Fatalf("Land at a stale sha = %v, want ErrConflict", err)
		}
	})

	t.Run("issue close", func(t *testing.T) {
		var is struct {
			IID int `json:"iid"`
		}
		if status := l.api(http.MethodPost, "/issues", map[string]string{"title": "outpost live test " + stamp}, &is); status != http.StatusCreated {
			t.Fatalf("creating an issue answered %d", status)
		}
		if err := gl.CloseIssue(ctx(), is.IID, "Done in the live test"); err != nil {
			t.Fatal(err)
		}
		got, err := gl.Issue(ctx(), int64(is.IID))
		if err != nil || got.State != "closed" {
			t.Fatalf("the issue after CloseIssue %+v, %v", got, err)
		}
	})
}
