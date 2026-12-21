package items_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// The problems of a spec the lane cannot drive.
const (
	unsupported201 = "spec 2.0.1 is not supported; supported: >= 1.6.3, < 2.0"
	specNotFound   = "spec not found in the workspace image"
)

// specView is a workspace's spec as its view shows it.
type specView struct {
	Root      bool    `json:"root"`
	Version   *string `json:"version"`
	Supported bool    `json:"supported"`
	Problem   string  `json:"problem"`
}

// basePackage is an active package for a spec root.
var basePackage = map[string]string{
	".specs/01_base/prd.md":            "---\nspec_id: \"01\"\nspec_name: \"base\"\ntitle: \"Base\"\nstatus: \"active\"\n---\n\n# Base\n\n## Intent\n\nThe base.\n",
	".specs/01_base/requirements.json": "{}\n",
	".specs/01_base/tasks.json":        "{}\n",
}

// registerFiles registers a Git workspace whose main branch holds the
// files, without touching its spec root.
func (f *fixture) registerFiles(t *testing.T, name string, files map[string]string) {
	t.Helper()
	repo := gitrepo.New(t)
	if len(files) > 0 {
		repo.Commit(t, "main", files, "add the files")
	}
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": name, "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": "registry.test/outpost/app:1",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering workspace %s: status %d: %s", name, r.Status, r.Body)
	}
}

// spec reads the workspace's spec from its view.
func (f *fixture) spec(t *testing.T, name string) specView {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/workspaces/"+name, f.admin.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("reading workspace %s: status %d: %s", name, r.Status, r.Body)
	}
	var v struct {
		Spec *specView `json:"spec"`
	}
	r.JSON(t, &v)
	if v.Spec == nil {
		t.Fatalf("workspace %s shows no spec: %s", name, r.Body)
	}
	return *v.Spec
}

func (f *fixture) recheck(t *testing.T, name string) {
	t.Helper()
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces/"+name+"/recheck", f.admin.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("rechecking workspace %s: status %d: %s", name, r.Status, r.Body)
	}
}

func wantSpec(t *testing.T, got specView, root bool, version string, supported bool, problem string) {
	t.Helper()
	gotVersion := "<null>"
	if got.Version != nil {
		gotVersion = *got.Version
	}
	if got.Root != root || gotVersion != version || got.Supported != supported || got.Problem != problem {
		t.Fatalf("spec = {root %v, version %s, supported %v, problem %q}, want {root %v, version %s, supported %v, problem %q}",
			got.Root, gotVersion, got.Supported, got.Problem, root, version, supported, problem)
	}
}

func TestWorkspace_SpecProbe(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.registerFiles(t, "s", basePackage)
	wantSpec(t, f.spec(t, "s"), true, "1.6.3", true, "")

	f.registerFiles(t, "plain", nil)
	wantSpec(t, f.spec(t, "plain"), false, "1.6.3", true, "")

	f.speca.SetSpecaVersion("speca v2.0.1")
	f.recheck(t, "s")
	wantSpec(t, f.spec(t, "s"), true, "2.0.1", false, unsupported201)

	f.speca.RemoveSpeca()
	f.recheck(t, "s")
	wantSpec(t, f.spec(t, "s"), true, "<null>", false, specNotFound)

	// The probe's containers and volumes are gone.
	for _, c := range f.local.Containers() {
		if !c.Removed {
			t.Errorf("container %s (%s) was left", c.ID, c.Name)
		}
	}
	for _, v := range f.local.Volumes() {
		if strings.HasPrefix(v, "outpost-spec-") {
			t.Errorf("volume %s was left", v)
		}
	}

	r := f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{
		"workspace": "plain", "kind": "feature", "title": "T", "text": "Do T"})
	wantError(t, r, http.StatusConflict, "initialise spec first")
}

// planning creates an unplanned item of A on w and moves it to planning
// with no step due, so that the loop leaves it to the test.
func (f *fixture) planning(t *testing.T, title string) int64 {
	t.Helper()
	n := f.newItem(t, f.a, "w", title).Number
	move(t, f, n, items.EventPlan)
	return n
}

// thread answers the texts of the item's thread.
func (f *fixture) threadTexts(t *testing.T, n int64) []string {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT n.text FROM outpost_item_thread t JOIN outpost_item_notices n ON n.id = t.ref_id
		WHERE t.item_number = ? AND t.type = 'notice' ORDER BY t.id`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func hasText(texts []string, want string) bool {
	for _, s := range texts {
		if s == want {
			return true
		}
	}
	return false
}

// execsHolding counts the local engine's execs whose command line holds s.
func (f *fixture) execsHolding(s string) int {
	n := 0
	for _, e := range f.local.Execs() {
		if strings.Contains(strings.Join(e.Cmd, " "), s) {
			n++
		}
	}
	return n
}

func TestSession_RefusesSpec(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.speca.SetSpecaVersion("speca v2.0.1")
	one := f.planning(t, "One")

	if err := f.Items().StartSession(ctx, one, items.StepPlanner); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if it := f.item(t, one); it.State != items.StateNew || it.StepDue != "" {
		t.Fatalf("item %d is %s with step %q due, want new with none", one, it.State, it.StepDue)
	}
	if !hasText(f.threadTexts(t, one), unsupported201) {
		t.Errorf("item %d's thread %q lacks %q", one, f.threadTexts(t, one), unsupported201)
	}
	refused := false
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, one) {
		refused = refused || e["event"] == items.EventRefused && e["to"] == items.StateNew
	}
	if !refused {
		t.Errorf("no item.state event refused for item %d", one)
	}
	if f.execsHolding("speca --version") == 0 {
		t.Error("no exec ran speca --version")
	}
	if n := f.execsHolding("claude"); n != 0 {
		t.Errorf("%d execs ran claude, want none", n)
	}
	wantSpec(t, f.spec(t, "w"), true, "2.0.1", false, unsupported201)

	two := f.planning(t, "Two")
	f.speca.RemoveSpeca()
	if err := f.Items().StartSession(ctx, two, items.StepPlanner); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if it := f.item(t, two); it.State != items.StateNew {
		t.Fatalf("item %d is %s, want new", two, it.State)
	}
	if !hasText(f.threadTexts(t, two), specNotFound) {
		t.Errorf("item %d's thread %q lacks %q", two, f.threadTexts(t, two), specNotFound)
	}
	wantSpec(t, f.spec(t, "w"), true, "<null>", false, specNotFound)

	three := f.planning(t, "Three")
	if err := f.Items().StartSession(ctx, three, items.StepReviewer); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	it := f.item(t, three)
	if it.State != items.StatePlanning || it.StepDue != "" || it.FailedStep != items.StepReviewer {
		t.Fatalf("item %d is %s, step %q due, failed step %q; want planning, none, reviewer", three, it.State, it.StepDue, it.FailedStep)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'decision' AND kind = 'session_failed' AND item_ref = ?
		AND state = 'open' AND to_id = ? AND body LIKE ?`, "3", f.a.ID, "%"+specNotFound+"%"); n != 1 {
		t.Errorf("%d open session_failed decisions for item 3 to A with the problem, want 1", n)
	}
	if !hasText(f.threadTexts(t, three), specNotFound) {
		t.Errorf("item %d's thread %q lacks %q", three, f.threadTexts(t, three), specNotFound)
	}

	// A step the item's state does not allow starts nothing.
	execs := len(f.local.Execs())
	if err := f.Items().StartSession(ctx, one, items.StepPlanner); err == nil || err.Error() != "item is new" {
		t.Fatalf("StartSession on a new item = %v, want \"item is new\"", err)
	}
	if got := len(f.local.Execs()); got != execs {
		t.Errorf("%d execs ran, want none", got-execs)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE state = 'running'`); n != 0 {
		t.Errorf("%d sessions running, want none", n)
	}
	for _, c := range f.local.Containers() {
		if !c.Removed {
			t.Errorf("container %s (%s) was left", c.ID, c.Name)
		}
	}
}
