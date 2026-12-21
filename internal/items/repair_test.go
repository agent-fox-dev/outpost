package items_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// breakOutput is what the scripted health command prints when the
// landing of the first item breaks the default branch.
const breakOutput = "2 tests failed"

// breakMain lands item n, makes the health command fail on the landed
// commit with breakOutput and answers the repair item made for it.
func (f *landFixture) breakMain(t *testing.T, n int64, h *health) int64 {
	t.Helper()
	f.landOnce()
	if f.item(t, n).State != items.StateVerifying {
		t.Fatalf("item %d did not land: %s", n, f.item(t, n).State)
	}
	h.push(t, 1, breakOutput+"\n")
	f.landOnce()
	var r int64
	if err := f.DB().SqlDB.QueryRow(`SELECT number FROM outpost_items WHERE repair_of = ?`, n).Scan(&r); err != nil {
		t.Fatalf("no repair item of item %d: %v", n, err)
	}
	return r
}

// toLanding moves the item n to landing as landingItem seeds one: a
// commit of its own on its branch, version 1 passed and its change.
func (f *fixture) toLanding(t *testing.T, n int64, l landing) {
	t.Helper()
	head := l.repo.Commit(t, items.Branch(n), map[string]string{fmt.Sprintf("item-%d.txt", n): fmt.Sprintf("item %d\n", n)},
		fmt.Sprintf("work of item %d", n))
	var change, hubVersion any
	if l.change != 0 {
		raw, _ := json.Marshal(map[string]any{"number": l.change, "url": fmt.Sprintf("https://hub.example/changes/%d", l.change), "draft": false})
		change = string(raw)
	}
	if l.p != nil {
		hubVersion = 1
		l.p.AddChange("p", fakeparley.Change{Number: l.change, State: "open", SourceWorkspace: "p",
			SourceBranch: items.Branch(n), Version: 1, HeadSHA: head})
	}
	f.exec(t, `INSERT INTO outpost_item_versions (item_number, version, sha, hub_version, gate, review, created_at)
		VALUES (?, 1, ?, ?, 'passed', 'passed', '2026-12-01T00:00:00.000Z')`, n, head, hubVersion)
	f.exec(t, `UPDATE outpost_items SET state = 'landing', step_due = '', change = ?, landing_at = '2026-12-01T00:00:00.000Z',
		base_sha = ? WHERE number = ?`, change, l.repo.Head("main"), n)
}

// fileAt answers the file's content at the commit of the repository in
// dir, and whether it has the file.
func fileAt(t *testing.T, dir, commit, file string) (string, bool) {
	t.Helper()
	cmd := exec.Command("git", "show", commit+":"+file)
	cmd.Dir, cmd.Env = dir, gitrepo.Env()
	out, err := cmd.Output()
	return string(out), err == nil
}

func TestRepair_Heals(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	first := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	repair := f.breakMain(t, first, f.pHealth)
	third := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 6, p: f.p})
	f.toLanding(t, repair, landing{workspace: f.pID, repo: f.pRepo, change: 7, p: f.p})

	f.landOnce()
	if got := landRequests(f.p); !slices.Equal(got, []int{5, 7}) {
		t.Fatalf("land requests %v, want the repair's change 7 after change 5", got)
	}
	landed := f.item(t, repair).LandedSHA
	f.landOnce()
	if w := f.workspaceRow(t, f.pID); w.State != "green" || w.HealthySHA != landed {
		t.Fatalf("the workspace is %s at %s after the repair's health passed, want green at %s", w.State, w.HealthySHA, landed)
	}
	for _, n := range []int64{first, repair} {
		if !f.movedBy(t, n, items.StateVerifying, items.StatePublishing, items.EventHealthy) {
			t.Fatalf("item %d did not move to publishing after the repair: %v", n, f.itemEvents(t, f.a.ID, items.EventTypeState, n))
		}
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE reverted_at IS NOT NULL`); c != 0 {
		t.Fatalf("%d items reverted after a repair that healed", c)
	}

	// Once the repaired item and the repair are published, the next
	// item lands.
	for _, n := range []int64{first, repair} {
		if it := f.item(t, n); it.State != items.StateDone {
			t.Fatalf("item %d is %s, want done", n, it.State)
		}
	}
	if got := landRequests(f.p); !slices.Equal(got, []int{5, 7, 6}) {
		t.Fatalf("land requests %v, want item %d's change 6 last", got, third)
	}
}

// checkReports are the check reports p received on the change, as
// name=status:summary.
func checkReports(p *fakeparley.Hub, change int) []string {
	var out []string
	for _, r := range p.RequestsTo(fakeparley.RoutePutCheck) {
		if !strings.Contains(r.Path, fmt.Sprintf("/changes/%d/checks/", change)) {
			continue
		}
		var body struct{ Status, Summary string }
		_ = json.Unmarshal(r.Body, &body)
		out = append(out, r.Path[strings.LastIndex(r.Path, "/")+1:]+"="+body.Status+":"+body.Summary)
	}
	return out
}

// reverts are the changes of the revert requests p received, in order.
func reverts(p *fakeparley.Hub) []int {
	var out []int
	for _, r := range p.RequestsTo(fakeparley.RouteRevert) {
		parts := strings.Split(r.Path, "/")
		n, _ := strconv.Atoi(parts[len(parts)-2])
		out = append(out, n)
	}
	return out
}

// revertedChecks are the three checks passed with the revert's summary.
func revertedChecks(n int64) []string {
	summary := fmt.Sprintf("revert of item %d", n)
	return []string{"outpost-gate=passed:" + summary, "outpost-review=passed:" + summary, "outpost-release=passed:" + summary}
}

// planDecision is the body of item n's open plan decision to its owner A.
func (f *fixture) planDecision(t *testing.T, n int64) string {
	t.Helper()
	var bodies []string
	rows, err := f.DB().SqlDB.Query(`SELECT body FROM outpost_asks WHERE type = 'decision' AND kind = 'plan'
		AND item_ref = ? AND state = 'open' AND to_id = ?`, strconv.FormatInt(n, 10), f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, b)
	}
	if len(bodies) != 1 {
		t.Fatalf("item %d has %d open plan decisions, want one", n, len(bodies))
	}
	return bodies[0]
}

func TestRepair_Fails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// end ends the repair item r of the item n.
		end func(t *testing.T, f *landFixture, n, r int64)
		// reverted are the changes reverted, in order.
		reverted []int
	}{
		{name: "the repair's health fails", reverted: []int{7, 5}, end: func(t *testing.T, f *landFixture, n, r int64) {
			f.toLanding(t, r, landing{workspace: f.pID, repo: f.pRepo, change: 7, p: f.p})
			f.landOnce()
			if f.item(t, r).State != items.StateVerifying {
				t.Fatalf("repair %d did not land", r)
			}
			f.pHealth.push(t, 1, "still failing\n")
		}},
		{name: "the repair is abandoned", reverted: []int{5}, end: func(t *testing.T, f *landFixture, n, r int64) {
			if res := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(r, 10)+"/abandon", f.a.Key, nil); res.Status != http.StatusOK {
				t.Fatalf("abandoning the repair: %d %s", res.Status, res.Body)
			}
		}},
		{name: "the repair's failed session is abandoned", reverted: []int{5}, end: func(t *testing.T, f *landFixture, n, r int64) {
			ctx := clock.With(context.Background(), f.clock.Now)
			if err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error {
				_, err := decisions.Create(ctx, tx, decisions.New{Kind: "session_failed", ItemRef: items.Ref(r), To: f.a.ID,
					Title: "The planner failed", Body: "exit code 1"})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if res := f.answerAs(t, f.a, r, "session_failed", "abandon"); res.Status != http.StatusOK {
				t.Fatalf("answering abandon: %d %s", res.Status, res.Body)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandFixture(t, noTick)
			n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
			r := f.breakMain(t, n, f.pHealth)
			tc.end(t, f, n, r)
			f.landOnce()

			if got := reverts(f.p); !slices.Equal(got, tc.reverted) {
				t.Fatalf("revert requests %v, want %v", got, tc.reverted)
			}
			revert := 0
			for _, c := range f.p.Changes("p") {
				if c.SourceBranch == "revert-5" {
					revert = c.Number
				}
			}
			if got := checkReports(f.p, revert); !slices.Equal(got, revertedChecks(n)) {
				t.Fatalf("checks on the revert change %d: %v, want %v", revert, got, revertedChecks(n))
			}
			if got := landRequests(f.p); got[len(got)-1] != revert {
				t.Fatalf("land requests %v, want the revert change %d last", got, revert)
			}
			if _, has := fileAt(t, f.pRepo.Dir, "main", fmt.Sprintf("item-%d.txt", n)); has {
				t.Fatalf("main still holds item %d's file after the revert", n)
			}
			it := f.item(t, n)
			if it.State != items.StatePlanning || it.RevertedAt == "" {
				t.Fatalf("item %d is %s reverted at %q, want planning and reverted", n, it.State, it.RevertedAt)
			}
			if body := f.planDecision(t, n); !strings.Contains(body, breakOutput) {
				t.Fatalf("the plan decision's body %q does not hold the health output", body)
			}
			if got := f.item(t, r).State; got != items.StateAbandoned {
				t.Fatalf("repair %d is %s, want abandoned", r, got)
			}
			if w := f.workspaceRow(t, f.pID); w.State != "green" || w.HealthySHA != f.pRepo.Head("main") || w.LandingItem != 0 {
				t.Fatalf("the workspace after the revert: %+v, want green at main's head %s", w, f.pRepo.Head("main"))
			}
			if tc.name != "the repair is abandoned" {
				return
			}

			// Approve re-creates the branch with the change re-applied and
			// reworks it with the health finding.
			if res := f.answerAs(t, f.a, n, "plan", "approve"); res.Status != http.StatusOK {
				t.Fatalf("approving the plan: %d %s", res.Status, res.Body)
			}
			head := f.pRepo.Head(items.Branch(n))
			if p := parents(t, f.pRepo.Dir, head); len(p) != 1 || p[0] != f.pRepo.Head("main") {
				t.Fatalf("%s's head %s has parents %v, want main's head %s alone", items.Branch(n), head, p, f.pRepo.Head("main"))
			}
			if content, has := fileAt(t, f.pRepo.Dir, head, fmt.Sprintf("item-%d.txt", n)); !has || content != fmt.Sprintf("item %d\n", n) {
				t.Fatalf("the re-created branch lacks item %d's change", n)
			}
			if msg := gitOut(t, f.pRepo, "log", "-1", "--format=%s", head); !strings.HasPrefix(msg, "Revert ") {
				t.Fatalf("the re-created branch's head is %q, want a revert of the revert", msg)
			}
			it = f.item(t, n)
			if it.State != items.StateImplementing || it.RevertedAt != "" || it.Change != nil || it.StepDue != items.StepRework {
				t.Fatalf("item %d after approve: %s, reverted %q, change %+v, due %q; want a rework with no change", n, it.State, it.RevertedAt, it.Change, it.StepDue)
			}
			got := f.storedFindings(t, n)
			// The output is the health check's failure reason: the exit code,
			// then what the command printed.
			if len(got) != 1 || got[0].ID != "H1" || got[0].Source != "health" || got[0].Text != "the landing broke main" ||
				got[0].Output != "exit code 1\n"+breakOutput {
				t.Fatalf("findings %+v, want H1 of the health with the output %q", got, "exit code 1\n"+breakOutput)
			}
		})
	}
}

func TestRepair_FailsOnGitHubAndGit(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	abandon := func(r int64) {
		if res := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(r, 10)+"/abandon", f.a.Key, nil); res.Status != http.StatusOK {
			t.Fatalf("abandoning the repair: %d %s", res.Status, res.Body)
		}
	}

	// GitHub: the revert commit on revert/<n>, its pull request, the
	// three statuses on its head and the merge.
	g, gRepo, gID, gHealth := f.githubG(t, threeChecks, false)
	n := f.landingItem(t, landing{workspace: gID, repo: gRepo, change: 7})
	g.AddPull("acme/g", fakegithub.Pull{Number: 7, Head: items.Branch(n), Base: "main"})
	r := f.breakMain(t, n, gHealth)
	landed := f.item(t, n).LandedSHA
	abandon(r)
	f.landOnce()
	branch := fmt.Sprintf("revert/%d", n)
	head := gRepo.Head(branch)
	if head == "" {
		t.Fatalf("no branch %s", branch)
	}
	if p := parents(t, gRepo.Dir, head); len(p) != 1 || p[0] != landed {
		t.Fatalf("%s's head has parents %v, want the landing %s", branch, p, landed)
	}
	if _, has := fileAt(t, gRepo.Dir, head, fmt.Sprintf("item-%d.txt", n)); has {
		t.Fatalf("the revert commit keeps item %d's file", n)
	}
	pulls := g.RequestsTo(fakegithub.RouteCreatePull)
	var pull map[string]any
	_ = json.Unmarshal(pulls[len(pulls)-1].Body, &pull)
	if pull["head"] != branch || pull["base"] != "main" {
		t.Fatalf("the last pull request %s, want %s into main", pulls[len(pulls)-1].Body, branch)
	}
	var success []string
	for _, s := range g.RequestsTo(fakegithub.RouteCreateStatus) {
		var st map[string]any
		_ = json.Unmarshal(s.Body, &st)
		if strings.HasSuffix(s.Path, "/statuses/"+head) && st["state"] == "success" && st["description"] == fmt.Sprintf("revert of item %d", n) {
			success = append(success, st["context"].(string))
		}
	}
	if !slices.Equal(success, threeChecks) {
		t.Fatalf("statuses on the revert's head: %v, want the three checks", success)
	}
	if p := parents(t, gRepo.Dir, gRepo.Head("main")); len(p) != 2 || p[1] != head {
		t.Fatalf("main's head has parents %v, want the revert %s merged", p, head)
	}
	if it := f.item(t, n); it.State != items.StatePlanning || it.RevertedAt == "" {
		t.Fatalf("item %d is %s after the revert, want planning", n, it.State)
	}

	// Git: the revert commit on main.
	qRepo, qID, qHealth := f.gitQ(t)
	n = f.landingItem(t, landing{workspace: qID, repo: qRepo})
	r = f.breakMain(t, n, qHealth)
	landed = f.item(t, n).LandedSHA
	abandon(r)
	f.landOnce()
	head = qRepo.Head("main")
	if p := parents(t, qRepo.Dir, head); len(p) != 1 || p[0] != landed {
		t.Fatalf("main's head has parents %v, want the landing %s", p, landed)
	}
	if _, has := fileAt(t, qRepo.Dir, head, fmt.Sprintf("item-%d.txt", n)); has {
		t.Fatalf("main keeps item %d's file after the revert", n)
	}
	if it := f.item(t, n); it.State != items.StatePlanning || it.RevertedAt == "" {
		t.Fatalf("item %d is %s after the revert, want planning", n, it.State)
	}
	if w := f.workspaceRow(t, qID); w.State != "green" || w.HealthySHA != head {
		t.Fatalf("q after the revert: %+v, want green at %s", w, head)
	}
}

func TestRepair_RevertDoesNotHeal(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	r := f.breakMain(t, n, f.pHealth)
	if res := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(r, 10)+"/abandon", f.a.Key, nil); res.Status != http.StatusOK {
		t.Fatalf("abandoning the repair: %d %s", res.Status, res.Body)
	}
	f.pHealth.push(t, 1, "still red\n")
	f.landOnce()
	if f.item(t, n).RevertedAt == "" {
		t.Fatalf("item %d was not reverted", n)
	}
	open := f.openAdminDecisions(t, n, "main_red")
	if len(open) != 2 || !slices.Equal(open[f.admin.ID], []string{"resume"}) || !slices.Equal(open[f.y.ID], []string{"resume"}) {
		t.Fatalf("open main_red decisions %v, want resume to X and Y", open)
	}
	if w := f.workspaceRow(t, f.pID); w.State != "red" || !strings.Contains(w.Reason, "still red") {
		t.Fatalf("the workspace is %s for %q, want red for the revert's health", w.State, w.Reason)
	}

	// Resume with the health command failing: red, and asked again.
	f.pHealth.push(t, 1, "red again\n")
	if res := f.answerAs(t, f.admin, n, "main_red", "resume"); res.Status != http.StatusOK {
		t.Fatalf("resume: %d %s", res.Status, res.Body)
	}
	if w := f.workspaceRow(t, f.pID); w.State != "red" || !strings.Contains(w.Reason, "red again") {
		t.Fatalf("the workspace is %s for %q, want red again", w.State, w.Reason)
	}
	if open := f.openAdminDecisions(t, n, "main_red"); len(open) != 2 {
		t.Fatalf("open main_red decisions %v after a failing resume, want new ones to X and Y", open)
	}

	// Resume with the health command passing: green.
	if res := f.answerAs(t, f.y, n, "main_red", "resume"); res.Status != http.StatusOK {
		t.Fatalf("resume: %d %s", res.Status, res.Body)
	}
	if w := f.workspaceRow(t, f.pID); w.State != "green" {
		t.Fatalf("the workspace is %s after a passing resume, want green", w.State)
	}

	// A revert whose health run was cut short, the item planning and its
	// revert still due, runs the health command at the next pass and
	// reverts nothing again.
	reverts := len(f.p.RequestsTo(fakeparley.RouteRevert))
	f.exec(t, `UPDATE outpost_workspaces SET state = 'red', state_reason = 'health failed' WHERE id = ?`, f.pID)
	f.exec(t, `UPDATE outpost_items SET revert_due = 1 WHERE number = ?`, n)
	f.landOnce()
	if w := f.workspaceRow(t, f.pID); w.State != "green" {
		t.Fatalf("the workspace is %s after the cut-short revert's health run, want green", w.State)
	}
	if got := len(f.p.RequestsTo(fakeparley.RouteRevert)); got != reverts {
		t.Fatalf("%d revert requests after the cut-short revert, want %d", got, reverts)
	}
	if due := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE number = ? AND revert_due = 1`, n); due != 0 {
		t.Fatalf("item %d's revert is still due", n)
	}
	if it := f.item(t, n); it.State != items.StatePlanning {
		t.Fatalf("item %d is %s, want planning", n, it.State)
	}
}
