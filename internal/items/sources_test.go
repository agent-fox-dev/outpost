package items_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// parleyWorkspace registers the Parley workspace web of a fake Parley hub
// whose default branch holds the spec root.
func (f *fixture) parleyWorkspace(t *testing.T) *fakeparley.Hub {
	t.Helper()
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	repo.Commit(t, gitrepo.DefaultBranch, basePackage, "add the spec root")
	p.SetPolicy("web", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{
		Checks: []string{"outpost-gate", "outpost-review", "outpost-release"}, FreshChecks: true,
	}})
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": "web", "hub": "parley", "repo": "web", "hub_url": p.URL(), "credential": p.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": "registry.test/outpost/web:1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering web: %d %s", r.Status, r.Body)
	}
	return p
}

// githubWorkspace registers the GitHub workspace gh of a fake GitHub hub
// whose default branch holds the spec root.
func (f *fixture) githubWorkspace(t *testing.T) *fakegithub.Hub {
	t.Helper()
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/gh")
	repo.Commit(t, gitrepo.DefaultBranch, basePackage, "add the spec root")
	g.SetProtection("acme/gh", "main", &fakegithub.Protection{Contexts: []string{"outpost-gate", "outpost-review", "outpost-release"}})
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": "gh", "hub": "github", "repo": "acme/gh", "hub_url": g.URL(), "credential": g.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": "registry.test/outpost/gh:1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering gh: %d %s", r.Status, r.Body)
	}
	return g
}

// created decodes a 201 answer as an item view, failing the test on any
// other status.
func created(t *testing.T, r *servertest.Response) items.View {
	t.Helper()
	if r.Status != http.StatusCreated {
		t.Fatalf("status %d: %s", r.Status, r.Body)
	}
	var v items.View
	r.JSON(t, &v)
	return v
}

func TestItems_FromIssue(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.parleyWorkspace(t)
	p.AddIssue("web", fakeparley.Issue{Number: 7, Title: "Fix y", Body: "y breaks"})
	p.AddIssue("web", fakeparley.Issue{Number: 8, Title: strings.Repeat("t", 250)})
	post := func(body map[string]any) *servertest.Response {
		return f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, body)
	}
	v := created(t, post(map[string]any{"workspace": "web", "kind": "defect", "issue": 7, "plan": false}))
	if v.Title != "Fix y" || v.Text != "y breaks" || v.Issue == nil || v.Issue.Number != 7 ||
		!strings.HasPrefix(v.Issue.URL, "https://forge.example/") || !strings.HasSuffix(v.Issue.URL, "/web/issues/7") {
		t.Fatalf("the item from issue 7 is %+v (issue %+v)", v, v.Issue)
	}
	long := created(t, post(map[string]any{"workspace": "web", "kind": "defect", "issue": 8, "plan": false}))
	if r := []rune(long.Title); len(r) != 200 || r[199] != '…' {
		t.Fatalf("a 250-character title became %d characters: %q", len(r), long.Title)
	}
	if want := "Imported from issue 8: " + strings.Repeat("t", 250); long.Text != want {
		t.Fatalf("an issue without a body gives the text %q", long.Text)
	}
	wantError(t, post(map[string]any{"workspace": "web", "kind": "defect", "issue": 99}), http.StatusNotFound, "issue 99 not found")
	wantError(t, post(map[string]any{"workspace": "w", "kind": "defect", "issue": 7}), http.StatusConflict, "no issues on this hub")
	wantError(t, post(map[string]any{"workspace": "web", "kind": "defect", "issue": 7, "text": "x", "title": "x"}),
		http.StatusBadRequest, "give either text or issue")

	g := f.githubWorkspace(t)
	g.AddIssue("acme/gh", fakegithub.Issue{Number: 3, Title: "Fix z", Body: "z breaks"})
	gv := created(t, post(map[string]any{"workspace": "gh", "kind": "defect", "issue": 3, "plan": false}))
	if gv.Title != "Fix z" || gv.Text != "z breaks" || gv.Issue == nil || gv.Issue.URL != "https://github.example/acme/gh/issues/3" {
		t.Fatalf("the item from GitHub issue 3 is %+v (issue %+v)", gv, gv.Issue)
	}
	wantError(t, post(map[string]any{"workspace": "gh", "kind": "defect", "issue": 99}), http.StatusNotFound, "issue 99 not found")
}

// draftPackage is a draft package 02 on the default branch.
var draftPackage = map[string]string{
	".specs/02_draft/prd.md": "---\nspec_id: \"02\"\nspec_name: \"draft\"\ntitle: \"A draft\"\nstatus: \"draft\"\n" +
		"intent_hash: null\nschema_version: 3\n---\n\n# A draft\n\n## Intent\n\nNot yet.\n",
	".specs/02_draft/requirements.json": "{}\n",
	".specs/02_draft/tasks.json":        "{}\n",
}

func TestItems_FromPackage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.repoW.Commit(t, "main", draftPackage, "add a draft")
	post := func(body map[string]any) *servertest.Response {
		return f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, body)
	}
	v := created(t, post(map[string]any{"workspace": "w", "kind": "change", "package": "01"}))
	if v.State != items.StateReady || v.Package == nil || v.Package.SpecID != "01" || v.Package.SpecName != "base" ||
		v.Package.SpecDir != ".specs/01_base" || v.Package.Status != "active" || v.Title == "" {
		t.Fatalf("the item from package 01 is %+v (package %+v)", v, v.Package)
	}
	var title string
	for line := range strings.SplitSeq(basePackage[".specs/01_base/prd.md"], "\n") {
		if rest, ok := strings.CutPrefix(line, "title: "); ok {
			title = strings.Trim(rest, `"`)
		}
	}
	if v.Title != title {
		t.Fatalf("the item's title is %q, want the package's %q", v.Title, title)
	}
	for _, c := range f.local.Containers() {
		if strings.HasPrefix(c.Name, items.Volume(v.Number)) {
			t.Fatalf("a session of the item ran in %s", c.Name)
		}
	}
	for _, e := range f.local.Execs() {
		if len(e.Cmd) > 0 && e.Cmd[0] == "claude" {
			t.Fatal("an agent ran")
		}
	}
	wantError(t, post(map[string]any{"workspace": "w", "kind": "change", "package": "42"}), http.StatusNotFound, "package 42 not found on main")
	wantError(t, post(map[string]any{"workspace": "w", "kind": "change", "package": "02"}), http.StatusConflict, "package 02 is draft, not active")
}

// seedTask stores task n of the owner on the workspace, with the
// transcript of the user's and the agent's texts, archived when asked.
func (f *fixture) seedTask(t *testing.T, n int64, workspaceID, owner string, archived bool, turns ...string) {
	t.Helper()
	id := uuid.NewString()
	var archivedAt any
	if archived {
		archivedAt = "2026-12-01T00:00:00.000Z"
	}
	f.exec(t, `INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt, owner_id,
		account_id, state, archived_at, created_at) VALUES (?, ?, 'task', ?, 'main', ?, 'claude-code', 'm', ?, ?, 'acct', 'idle', ?, ?)`,
		id, n, workspaceID, "outpost/"+strconv.FormatInt(n, 10), turns[0], owner, archivedAt, "2026-12-01T00:00:00.000Z")
	for i, text := range turns {
		kind, author := "user", any(owner)
		if i%2 == 1 {
			kind, author = "agent", nil
		}
		data, _ := json.Marshal(map[string]any{"text": text})
		f.exec(t, `INSERT INTO outpost_transcript (task_id, seq, at, kind, author, data) VALUES (?, ?, ?, ?, ?, ?)`,
			id, (i+1)*2-1, "2026-12-01T00:00:00.000Z", kind, author, string(data))
		data, _ = json.Marshal(map[string]any{"name": "Read"})
		f.exec(t, `INSERT INTO outpost_transcript (task_id, seq, at, kind, author, data) VALUES (?, ?, ?, 'tool', NULL, ?)`,
			id, (i+1)*2, "2026-12-01T00:00:00.000Z", string(data))
	}
}

func TestItems_Promote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cID, cKey := f.MakeMember(t, "c")
	f.seedTask(t, 1, f.wID, f.a.ID, false, "add x", "echo: add x")
	f.exec(t, `INSERT INTO outpost_task_grants (task_number, user_id, role) VALUES (1, ?, 'driver')`, cID)
	promote := func(n int64, key string) *servertest.Response {
		return f.Do(t, http.MethodPost, "/api/v1/tasks/"+strconv.FormatInt(n, 10)+"/promote", key,
			map[string]any{"kind": "feature", "title": "Add x"})
	}
	v := created(t, promote(1, f.a.Key))
	if v.Text != "## a\nadd x\n\n## agent\necho: add x" || v.SourceTask == nil || *v.SourceTask != 1 ||
		v.State != items.StatePlanning || v.Owner.ID != f.a.ID || v.Workspace.ID != f.wID || v.Title != "Add x" {
		t.Fatalf("the promoted item is %+v", v)
	}
	wantError(t, promote(1, f.b.Key), http.StatusNotFound, "task not found")
	wantError(t, promote(1, cKey), http.StatusForbidden, "only the owner can change this")

	f.seedTask(t, 2, f.vID, f.a.ID, false, "on v")
	if v := created(t, promote(2, f.a.Key)); v.Workspace.ID != f.vID {
		t.Fatalf("the item of task 2 is on %s, want v", v.Workspace.ID)
	}
	f.seedTask(t, 3, f.wID, f.a.ID, true, "archived")
	created(t, promote(3, f.a.Key))

	f.exec(t, `UPDATE outpost_workspaces SET items_allowed = 0, items_reason = 'the policy is weak' WHERE id = ?`, f.vID)
	f.seedTask(t, 4, f.vID, f.a.ID, false, "no items")
	wantError(t, promote(4, f.a.Key), http.StatusConflict, "the policy is weak")
}

func TestItems_Split(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	n := f.create(t, f.a.Key, map[string]any{"workspace": "v", "kind": "defect", "title": "Big", "text": "do A, B and C", "plan": false}).Number
	f.script(t, n, agenttest.AfSpecFile, agenttest.AfSpec{RemainingScopes: []agenttest.Scope{
		{Name: "b", Summary: "Part B", Text: "do B"}, {Name: "c", Summary: "Part C", Text: "do C"},
	}})
	f.script(t, n, agenttest.ReviewFile, []agenttest.ReviewAnswer{{Verdict: "object", Findings: []agenttest.ReviewFinding{{Text: "more"}}}, agree})
	f.plan(t, f.a.Key, n)
	eventually(t, 30*time.Second, "the item is split", func() bool { return hasText(f.threadTexts(t, n), "split into items 2, 3") })
	for i, want := range []struct{ title, text string }{{"Part B", "do B"}, {"Part C", "do C"}} {
		it := f.item(t, n+1+int64(i))
		if it.Kind != "defect" || it.WorkspaceID != f.vID || it.Title != want.title || it.Text != want.text ||
			it.State != items.StateNew || it.OwnerID != f.a.ID || it.Parent != n {
			t.Fatalf("item %d is %+v", n+1+int64(i), it)
		}
	}
	// The revision's result lists the scopes again; nothing more is split.
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	if f.sessions(t, n, items.StepRevision) != 1 {
		t.Fatalf("%d revisions, want 1", f.sessions(t, n, items.StepRevision))
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_items`); c != 3 {
		t.Fatalf("%d items, want 3", c)
	}
}
