package items_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// implementerModel is the implementer model of the implement fixture's
// workspace w.
const implementerModel = "claude-implementer-1"

// sealedBase is the package 01_base sealed.
var sealedBase = map[string]string{
	".specs/01_base/prd.md": "---\nspec_id: \"01\"\nspec_name: \"base\"\ntitle: \"Base\"\nstatus: \"sealed\"\n---\n\n# Base\n\n## Intent\n\nThe base.\n",
}

// specPackage is the files of the package <id>_<name> in the directory
// dir (.specs or .specs/archive) with the status, whose tasks.json's
// dependencies name deps in order, and with one task per state, numbered
// from 1, each recorded in progress.json with its state ("" leaves the
// task out, which speca reads as pending).
func specPackage(dir, id, name, status string, deps []string, states ...string) map[string]string {
	pkg := dir + "/" + id + "_" + name
	prd := fmt.Sprintf("---\nspec_id: %q\nspec_name: %q\ntitle: \"Package %s\"\nstatus: %q\nschema_version: 3\n---\n\n# Package %s\n\n## Intent\n\nPackage %s.\n",
		id, name, id, status, id, id)
	type dep struct {
		Spec   string `json:"spec"`
		Reason string `json:"reason"`
	}
	type task struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
	}
	type progress struct {
		ID    int    `json:"id"`
		State string `json:"state"`
	}
	ds := []dep{}
	for _, d := range deps {
		ds = append(ds, dep{Spec: d, Reason: "it builds on " + d})
	}
	ts, ps := []task{}, []progress{}
	for i, s := range states {
		ts = append(ts, task{ID: i + 1, Title: fmt.Sprintf("Task %d", i+1)})
		if s != "" {
			ps = append(ps, progress{ID: i + 1, State: s})
		}
	}
	tasks, _ := json.Marshal(map[string]any{"spec_id": id, "spec_name": name, "schema_version": 3, "dependencies": ds, "tasks": ts})
	prog, _ := json.Marshal(map[string]any{"spec_id": id, "spec_name": name, "schema_version": 3, "tasks": ps})
	return map[string]string{
		pkg + "/prd.md":            prd,
		pkg + "/requirements.json": "{}\n",
		pkg + "/tasks.json":        string(tasks) + "\n",
		pkg + "/progress.json":     string(prog) + "\n",
	}
}

// newImplementFixture is the plan fixture whose workspace w has the
// implementer model implementerModel, a default branch holding the sealed
// package 01_base, and the protected paths docs/** (approver B) and
// secrets/** (block), and A's item 1, ready with the active package
// 02_greeting on item-1 whose dependencies name 01.
func newImplementFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	f := newPlanFixture(t, opts...)
	f.exec(t, `UPDATE outpost_workspaces SET models = ? WHERE id = ?`,
		`{"implementer":{"model":"`+implementerModel+`"}}`, f.wID)
	f.repoW.Commit(t, "main", sealedBase, "seal the base")
	f.protect(t, "w", map[string]any{"glob": "docs/**", "approver": f.b.ID})
	f.protect(t, "w", map[string]any{"glob": "secrets/**", "block": true})
	if n := f.readyItem(t, "", "01"); n != 1 {
		t.Fatalf("the fixture's item is %d, want 1", n)
	}
	return f
}

// readyItem stores the next item of A on w, ready with the hold and the
// active package 02_greeting, whose dependencies name deps, committed on
// its branch, and answers its number. It is stored at once, as the loop
// finds it, with no event: nothing wakes the loop.
func (f *fixture) readyItem(t *testing.T, hold string, deps ...string) int64 {
	t.Helper()
	var n int64
	if err := f.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	head := f.repoW.Commit(t, items.Branch(n), specPackage(".specs", "02", "greeting", "active", deps, ""), "specify 02_greeting")
	pkg, _ := json.Marshal(items.Package{SpecID: "02", SpecName: "greeting", SpecDir: ".specs/02_greeting",
		Title: "Package 02", Status: "active", Head: head})
	now := "2026-12-01T00:00:00.000Z"
	f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, hold, owner_id, package, package_number,
		branch, created_at, updated_at) VALUES (?, ?, 'feature', ?, ?, 'ready', ?, ?, ?, '02', ?, ?, ?)`,
		n, f.wID, "Item "+strconv.FormatInt(n, 10), "Build package 02", hold, f.a.ID, string(pkg), items.Branch(n), now, now)
	return n
}

// implement posts the item's implement as the credential.
func (f *fixture) implement(t *testing.T, credential string, n int64) *servertest.Response {
	t.Helper()
	return f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/implement", credential, nil)
}

// implementPrompt is the implementer's prompt of the package dir.
func implementPrompt(dir string) string {
	return "/af-impl " + dir + " --unattended --no-merge --result /outpost/home/.outpost/af-impl-result.json"
}

// baseSHA is the commit item n's work is counted from.
func (f *fixture) baseSHA(t *testing.T, n int64) string {
	t.Helper()
	var sha string
	if err := f.DB().SqlDB.QueryRow(`SELECT base_sha FROM outpost_items WHERE number = ?`, n).Scan(&sha); err != nil {
		t.Fatal(err)
	}
	return sha
}

// wantImplementing checks that item n is implementing, moved there from
// ready by implement with an item.state event.
func (f *fixture) wantImplementing(t *testing.T, n int64) {
	t.Helper()
	if it := f.item(t, n); it.State != items.StateImplementing {
		t.Fatalf("item %d is %s, want implementing", n, it.State)
	}
	found := false
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, n) {
		if e["from"] == "ready" && e["to"] == "implementing" && e["event"] == "implement" {
			found = true
		}
	}
	if !found {
		t.Fatalf("item %d: no item.state event to implementing in %v", n, f.itemEvents(t, f.a.ID, items.EventTypeState, n))
	}
}

// wantImplementer checks that item n ran one implementer exec, of the
// implementer model in full mode, whose prompt is want.
func (f *fixture) wantImplementer(t *testing.T, n int64, want string) {
	t.Helper()
	eventually(t, 20*time.Second, "the implementer ran", func() bool { return len(f.prompts(n)) > 0 })
	execs := f.claudeExecs(n)
	if len(execs) != 1 {
		t.Fatalf("item %d ran %d claude execs, want 1", n, len(execs))
	}
	if cmd := execs[0].Cmd; flag(cmd, "--permission-mode") != "bypassPermissions" || flag(cmd, "--model") != implementerModel {
		t.Fatalf("the implementer ran %q, want bypassPermissions and the model %s", cmd, implementerModel)
	}
	if got := f.prompts(n)[0]; got != want {
		t.Fatalf("the implementer's prompt is %q, want %q", got, want)
	}
	if f.sessions(t, n, items.StepImplementer) != 1 {
		t.Fatalf("item %d ran %d implementer sessions, want 1", n, f.sessions(t, n, items.StepImplementer))
	}
}

// pauseWorkspace pauses or resumes workspace w as the Admin.
func (f *fixture) pauseWorkspace(t *testing.T, paused bool) {
	t.Helper()
	if r := f.Do(t, http.MethodPatch, "/api/v1/workspaces/w", f.admin.Key, map[string]any{"paused": paused}); r.Status != http.StatusOK {
		t.Fatalf("pausing w: %d %s", r.Status, r.Body)
	}
}

func TestImplement_Starts(t *testing.T) {
	t.Parallel()
	f := newImplementFixture(t)

	// The loop starts a ready item whose dependencies are finished.
	f.wantImplementer(t, 1, implementPrompt(".specs/02_greeting"))
	f.wantImplementing(t, 1)
	if got, want := f.baseSHA(t, 1), f.repoW.Head("item-1"); got != want {
		t.Fatalf("item 1's base is %q, want its branch's head %q", got, want)
	}

	// A held item and an item of a paused workspace start nothing, until
	// they are resumed.
	held := f.readyItem(t, items.HoldPaused, "01")
	time.Sleep(300 * time.Millisecond)
	f.pauseWorkspace(t, true)
	paused := f.readyItem(t, "", "01")
	time.Sleep(300 * time.Millisecond)
	for _, n := range []int64{held, paused} {
		if it := f.item(t, n); it.State != items.StateReady || f.sessions(t, n, items.StepImplementer) != 0 || len(f.claudeExecs(n)) != 0 {
			t.Fatalf("item %d: %s with %d implementer sessions, want ready with none", n, it.State, f.sessions(t, n, items.StepImplementer))
		}
	}
	f.pauseWorkspace(t, false)
	if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(held, 10)+"/resume", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("resume: %d %s", r.Status, r.Body)
	}
	for _, n := range []int64{held, paused} {
		eventually(t, 20*time.Second, fmt.Sprintf("item %d is implementing", n), func() bool {
			return f.item(t, n).State == items.StateImplementing
		})
	}

	// An item made ready from a package has no branch: its start makes
	// item-<n> at the default branch's head.
	f.repoW.Commit(t, "main", specPackage(".specs", "03", "solo", "active", []string{"01"}, ""), "add 03_solo")
	head := f.repoW.Head("main")
	solo := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "w", "kind": "change", "package": "03"}))
	branch := items.Branch(solo.Number)
	if solo.State != items.StateReady || slices.Contains(f.repoW.Branches(), branch) {
		t.Fatalf("the item of package 03 is %s with the branches %v, want ready without %s", solo.State, f.repoW.Branches(), branch)
	}
	f.wantImplementer(t, solo.Number, implementPrompt(".specs/03_solo"))
	if got := f.repoW.Head(branch); got != head {
		t.Fatalf("%s is at %q, want the default branch's head %q", branch, got, head)
	}
	if got := f.baseSHA(t, solo.Number); got != head {
		t.Fatalf("the item's base is %q, want %q", got, head)
	}

	// The moves of implementing and reviewing.
	for _, m := range []struct{ from, event, to string }{
		{"ready", "implement", "implementing"},
		{"implementing", "counted", "reviewing"},
		{"ready", "counted", "reviewing"},
		{"reviewing", "counted", "reviewing"},
		{"reviewing", "rework", "implementing"},
		{"implementing", "rereview", "reviewing"},
		{"reviewing", "passed", "landing"},
		{"reviewing", "accepted", "landing"},
	} {
		if to, hold, err := items.Next(m.from, "", m.event); err != nil || to != m.to || hold != "" {
			t.Errorf("%s -%s->: %q %q %v, want %s", m.from, m.event, to, hold, err, m.to)
		}
	}
	for _, from := range []string{"ready", "implementing"} {
		if _, _, err := items.Next(from, "", "passed"); err == nil || err.Error() != "item is "+from {
			t.Errorf("%s -passed->: %v, want item is %s", from, err, from)
		}
	}

	// POST /implement starts the implementer at once, with the pending
	// notes after the prompt, also when the loop ticks rarely.
	g := newImplementFixture(t, servertest.WithOptions(func(o *server.Options) { o.ItemTick = time.Hour }))
	g.Do(t, http.MethodPost, "/api/v1/items/1/notes", g.b.Key, map[string]any{"text": "keep it small"})
	r := g.implement(t, g.a.Key, 1)
	var v itemView
	r.JSON(t, &v)
	if r.Status != http.StatusAccepted || v.Number != 1 || v.State != items.StateImplementing {
		t.Fatalf("implement: %d %s", r.Status, r.Body)
	}
	g.wantImplementer(t, 1, implementPrompt(".specs/02_greeting")+"\n\nNotes for this session; follow them:\n- b: keep it small")
	g.wantImplementing(t, 1)

	// On Parley the branch is made in the item's fork.
	p := g.parleyWorkspace(t)
	web := created(t, g.Do(t, http.MethodPost, "/api/v1/items", g.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
	eventually(t, 20*time.Second, "the fork holds the item's branch", func() bool {
		fork := p.Repo("web--i" + strconv.FormatInt(web.Number, 10))
		return fork != nil && fork.Head(items.Branch(web.Number)) != ""
	})
	fork := p.Repo("web--i" + strconv.FormatInt(web.Number, 10))
	if got, want := fork.Head(items.Branch(web.Number)), p.Repo("web").Head("main"); got != want {
		t.Fatalf("the fork's %s is at %q, want the default branch's head %q", items.Branch(web.Number), got, want)
	}
	eventually(t, 20*time.Second, "the implementer ran on Parley", func() bool { return len(g.prompts(web.Number)) > 0 })
	if !strings.HasPrefix(g.prompts(web.Number)[0], implementPrompt(".specs/01_base")) {
		t.Fatalf("the implementer's prompt on Parley is %q", g.prompts(web.Number)[0])
	}
}

func TestImplement_Rejects(t *testing.T) {
	t.Parallel()
	f := newImplementFixture(t, servertest.WithOptions(func(o *server.Options) { o.ItemTick = time.Hour }))
	if r := f.implement(t, f.a.Key, 1); r.Status != http.StatusAccepted {
		t.Fatalf("implement: %d %s", r.Status, r.Body)
	}
	eventually(t, 20*time.Second, "the implementer runs", func() bool { return len(f.claudeExecs(1)) > 0 })

	wantError(t, f.implement(t, f.a.Key, 1), http.StatusConflict, "an implementer session is already running")
	fresh := f.newItem(t, f.a, "w", "fresh").Number
	wantError(t, f.implement(t, f.a.Key, fresh), http.StatusConflict, "item is new")

	// 01 is unfinished on the default branch from here on.
	f.repoW.Commit(t, "main", specPackage(".specs", "01", "base", "active", nil, "done", ""), "reopen the base")
	waiting := f.readyItem(t, "", "01")
	wantError(t, f.implement(t, f.a.Key, waiting), http.StatusConflict, "waiting for package 01")
	wantError(t, f.implement(t, f.b.Key, waiting), http.StatusForbidden, "only the item's owner or an Admin can do this")

	// The hold comes first, also before a running implementer.
	path := "/api/v1/items/"
	for _, n := range []int64{waiting, 1} {
		if r := f.Do(t, http.MethodPost, path+strconv.FormatInt(n, 10)+"/pause", f.a.Key, nil); r.Status != http.StatusOK {
			t.Fatalf("pause: %d %s", r.Status, r.Body)
		}
		wantError(t, f.implement(t, f.a.Key, n), http.StatusConflict, "item is paused")
		if r := f.Do(t, http.MethodPost, path+strconv.FormatInt(n, 10)+"/resume", f.a.Key, nil); r.Status != http.StatusOK {
			t.Fatalf("resume: %d %s", r.Status, r.Body)
		}
	}
	move(t, f, waiting, items.EventTakeOver)
	wantError(t, f.implement(t, f.a.Key, waiting), http.StatusConflict, "item is taken_over")
	move(t, f, waiting, items.EventGiveBack)

	// The paused workspace comes next, before a running implementer and
	// the state.
	f.pauseWorkspace(t, true)
	for _, n := range []int64{waiting, 1, fresh} {
		wantError(t, f.implement(t, f.a.Key, n), http.StatusConflict, "workspace w is paused")
	}
	// The hold comes before the paused workspace.
	if r := f.Do(t, http.MethodPost, path+strconv.FormatInt(waiting, 10)+"/pause", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("pause: %d %s", r.Status, r.Body)
	}
	wantError(t, f.implement(t, f.a.Key, waiting), http.StatusConflict, "item is paused")
	if r := f.Do(t, http.MethodPost, path+strconv.FormatInt(waiting, 10)+"/resume", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("resume: %d %s", r.Status, r.Body)
	}
	f.pauseWorkspace(t, false)

	// The state comes before the dependencies.
	f.exec(t, `UPDATE outpost_items SET state = 'reviewing' WHERE number = ?`, waiting)
	wantError(t, f.implement(t, f.a.Key, waiting), http.StatusConflict, "item is reviewing")
	f.exec(t, `UPDATE outpost_items SET state = 'ready' WHERE number = ?`, waiting)

	// Nothing started on a refusal.
	if n := len(f.claudeExecs(1)); n != 1 || f.sessions(t, 1, items.StepImplementer) != 1 {
		t.Fatalf("item 1 ran %d claude execs and %d implementer sessions, want 1 each", n, f.sessions(t, 1, items.StepImplementer))
	}
	for _, n := range []int64{waiting, fresh} {
		it := f.item(t, n)
		if len(f.claudeExecs(n)) != 0 || f.sessions(t, n, items.StepImplementer) != 0 || it.StepDue != "" || it.Hold != "" {
			t.Fatalf("item %d: %d claude execs, %d implementer sessions, step due %q, hold %q after the refusals",
				n, len(f.claudeExecs(n)), f.sessions(t, n, items.StepImplementer), it.StepDue, it.Hold)
		}
	}
	if s := f.item(t, waiting).State; s != items.StateReady {
		t.Fatalf("the waiting item is %s, want ready", s)
	}
	if s := f.item(t, fresh).State; s != items.StateNew {
		t.Fatalf("the new item is %s, want new", s)
	}
}
