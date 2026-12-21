package items_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

func TestVerify_Passes(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	f.landOnce()
	landed := f.item(t, n).LandedSHA
	if landed == "" {
		t.Fatalf("item %d did not land", n)
	}
	before := len(f.local.Runs())
	f.landOnce()

	if runs := f.pHealth.runs(); len(runs) == 0 || runs[len(runs)-1] != landed {
		t.Fatalf("the health command ran on %v, want the landed commit %s last", runs, landed)
	}
	found := false
	for _, r := range f.local.Runs()[before:] {
		found = found || slices.Equal(r.Cmd, []string{"sh", "-c", f.pHealth.command()}) && r.Workdir == "/workspace"
	}
	if !found {
		t.Fatalf("no health container ran the workspace's health command in /workspace: %+v", f.local.Runs()[before:])
	}
	if !f.movedBy(t, n, items.StateVerifying, items.StatePublishing, items.EventHealthy) {
		t.Fatalf("item %d did not move to publishing after its health passed: %v", n, f.itemEvents(t, f.a.ID, items.EventTypeState, n))
	}
	if w := f.workspaceRow(t, f.pID); w.HealthySHA != landed || w.State != "green" {
		t.Fatalf("the workspace is %s with the healthy head %s, want green at %s", w.State, w.HealthySHA, landed)
	}
}

// movedBy reports whether item n moved from one state to another by the
// event.
func (f *fixture) movedBy(t *testing.T, n int64, from, to, event string) bool {
	t.Helper()
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, n) {
		if e["from"] == from && e["to"] == to && e["event"] == event {
			return true
		}
	}
	return false
}

// readyItemOn stores the next item of A ready on the workspace, its
// branch holding the active package 02_greeting, created before every
// other item, and answers its number.
func (f *fixture) readyItemOn(t *testing.T, workspace string, repo *gitrepo.Repo) int64 {
	t.Helper()
	var n int64
	if err := f.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	head := repo.Commit(t, items.Branch(n), specPackage(".specs", "02", "greeting", "active", nil, ""), "specify 02_greeting")
	pkg, _ := json.Marshal(items.Package{SpecID: "02", SpecName: "greeting", SpecDir: ".specs/02_greeting",
		Title: "Package 02", Status: "active", Head: head})
	f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, package, package_number,
		branch, created_at, updated_at) VALUES (?, ?, 'feature', ?, 'Build package 02', 'ready', ?, ?, '02', ?, ?, ?)`,
		n, workspace, "Item "+strconv.FormatInt(n, 10), f.a.ID, string(pkg), items.Branch(n),
		"2026-01-01T00:00:00.000Z", "2026-01-01T00:00:00.000Z")
	return n
}

func TestVerify_Fails(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	f.landOnce()
	landed := f.item(t, n).LandedSHA
	// A ready item made before the repair item, which it must not start
	// ahead of.
	ready := f.readyItemOn(t, f.pID, f.pRepo)
	f.pHealth.push(t, 1, "2 tests failed\n")
	f.landOnce()

	w := f.workspaceRow(t, f.pID)
	if want := "health failed on " + sha7(landed) + ": exit code 1\n2 tests failed"; w.State != "red" || w.Reason != want {
		t.Fatalf("the workspace is %s for %q, want red for %q", w.State, w.Reason, want)
	}
	if it := f.item(t, n); it.State != items.StateVerifying {
		t.Fatalf("item %d is %s after its health failed, want verifying", n, it.State)
	}
	f.landOnce()
	var repair int64
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE repair_of = ?`, n); c != 1 {
		t.Fatalf("%d repair items of item %d, want exactly one", c, n)
	}
	if err := f.DB().SqlDB.QueryRow(`SELECT number FROM outpost_items WHERE repair_of = ?`, n).Scan(&repair); err != nil {
		t.Fatal(err)
	}
	r := f.item(t, repair)
	if r.Kind != "defect" || r.OwnerID != f.a.ID || r.Title != "Repair main after item "+strconv.FormatInt(n, 10) ||
		!strings.Contains(r.Text, "2 tests failed") || !strings.Contains(r.Text, "#5") || r.PlanApproval || r.RepairOf != n ||
		r.State != items.StatePlanning || r.StepDue != items.StepPlanner {
		t.Fatalf("repair item %+v, want a defect of A repairing item %d, planning, its text the output and change 5", r, n)
	}

	// Nothing else lands, is pushed or starts while the workspace is red;
	// the repair item is planned.
	third := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 6, p: f.p})
	if ready > repair {
		t.Fatalf("the ready item %d was made after the repair item %d", ready, repair)
	}
	f.landOnce()
	f.Items().RunOnce(context.Background())
	eventually(t, 30*time.Second, "the repair item's planner starts", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ?`, repair) > 0
	})
	f.Items().RunOnce(context.Background())
	time.Sleep(300 * time.Millisecond)
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ?`, ready); c != 0 {
		t.Fatalf("ready item %d started %d sessions on a red workspace", ready, c)
	}
	if got := landRequests(f.p); !slices.Equal(got, []int{5}) {
		t.Fatalf("land requests %v on a red workspace, want item %d's alone", got, n)
	}
	for _, req := range f.p.Requests() {
		if strings.HasSuffix(req.Path, "/push") {
			t.Fatalf("a push %s %s after the failed health check", req.Method, req.Path)
		}
	}

	// The landed item goes back to planning; the workspace stays red.
	f.move(t, n, items.EventReverted)
	if w := f.workspaceRow(t, f.pID); w.LandingItem != 0 {
		t.Fatalf("the workspace's landing is held by item %d after the revert", w.LandingItem)
	}
	f.landOnce()
	if got := landRequests(f.p); !slices.Equal(got, []int{5}) {
		t.Fatalf("land requests %v on a red workspace, want item %d's alone", got, n)
	}
	reason, _ := items.WhyNotLand(context.Background(), f.DB().SqlDB, third, hub.SyncResult{Default: "up_to_date"},
		hub.Policy{Default: hub.Requirement{Checks: threeChecks}})
	if reason != "workspace p is red" {
		t.Fatalf("WhyNotLand(%d) = %q, want workspace p is red", third, reason)
	}

	// Once the workspace is green the ready item starts.
	f.exec(t, `UPDATE outpost_workspaces SET state = 'green', state_reason = '' WHERE id = ?`, f.pID)
	f.Items().RunOnce(context.Background())
	eventually(t, 30*time.Second, "the ready item starts on the green workspace", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ?`, ready) > 0
	})
}
