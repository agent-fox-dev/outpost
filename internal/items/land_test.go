package items_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// noTick runs no loop: the test runs the landing pass itself.
var noTick = servertest.WithOptions(func(o *server.Options) { o.ItemTick = -1 })

// threeChecks are Outpost's checks, which the policies require.
var threeChecks = []string{"outpost-gate", "outpost-review", "outpost-release"}

// sha7 is a commit's short form, as the reasons name it.
func sha7(sha string) string { return sha[:7] }

func TestLand_Conditions(t *testing.T) {
	t.Run("the rule", func(t *testing.T) {
		fewChecks(t, 30)
		f := newLandFixture(t, noTick)
		ctx := context.Background()
		change := 1000
		rapid.Check(t, func(rt *rapid.T) {
			repair := rapid.Bool().Draw(rt, "repair")
			hold := rapid.SampledFrom([]string{"", "paused"}).Draw(rt, "hold")
			paused := rapid.Bool().Draw(rt, "workspace paused")
			state := rapid.SampledFrom([]string{"green", "red", "held"}).Draw(rt, "workspace state")
			policyOK := rapid.Bool().Draw(rt, "policy requires the checks")
			holder := rapid.SampledFrom([]string{"none", "repaired", "other"}).Draw(rt, "landing held by")
			syncKind := rapid.SampledFrom([]string{"up_to_date", "ahead", "ff_healthy", "ff_pass", "ff_fail", "diverged"}).Draw(rt, "sync")

			// Nothing of an earlier draw is left waiting.
			f.exec(t, `UPDATE outpost_items SET state = 'abandoned' WHERE state <> 'abandoned'`)
			f.exec(t, `UPDATE outpost_asks SET state = 'cancelled' WHERE state = 'open'`)
			f.pHealth.clear(t)

			head := f.pRepo.Head("main")
			tip, healthy := head, head
			if strings.HasPrefix(syncKind, "ff_") {
				change++
				tip = f.pRepo.Commit(t, "main", map[string]string{fmt.Sprintf("origin-%d.txt", change): "origin\n"}, "a commit of origin")
				if syncKind == "ff_healthy" {
					healthy = tip
				}
			}
			result := map[string]string{"up_to_date": "up_to_date", "ahead": "ahead", "diverged": "diverged"}[syncKind]
			if result == "" {
				result = "fast_forward"
			}
			f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: result, LocalSHA: tip, OriginSHA: tip})
			checks := threeChecks
			if !policyOK {
				checks = threeChecks[:2]
			}
			f.p.SetPolicy("p", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: checks, FreshChecks: true}})

			var repaired, other int64
			if repair {
				change++
				repaired = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: change, p: f.p})
				f.exec(t, `UPDATE outpost_items SET state = 'verifying' WHERE number = ?`, repaired)
			}
			var landingItem any
			switch {
			case holder == "repaired" && repair:
				landingItem = repaired
			case holder != "none":
				change++
				other = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: change, p: f.p})
				f.exec(t, `UPDATE outpost_items SET state = 'verifying' WHERE number = ?`, other)
				landingItem = other
			}
			change++
			n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: change, p: f.p, repairOf: repaired})
			f.exec(t, `UPDATE outpost_items SET hold = ? WHERE number = ?`, hold, n)
			f.exec(t, `UPDATE outpost_workspaces SET paused = ?, state = ?, landing_item = ?, healthy_sha = ? WHERE id = ?`,
				paused, state, landingItem, healthy, f.pID)
			if syncKind == "ff_fail" {
				f.pHealth.push(t, 1, "broken\n")
			}

			// The reference rule, in its order.
			want := ""
			switch {
			case hold != "":
				want = "item is paused"
			case paused:
				want = "workspace p is paused"
			case state != "green" && !repair:
				want = "workspace p is " + state
			case !policyOK:
				want = "policy no longer requires outpost-release"
			case other != 0:
				want = fmt.Sprintf("item %d is landing", other)
			case syncKind == "diverged":
				want = "origin has diverged"
			case syncKind == "ff_pass" || syncKind == "ff_fail":
				want = "the health command has not passed on " + sha7(tip)
			}
			policy := hub.Policy{Default: hub.Requirement{Checks: checks, FreshChecks: true}}
			reason, ok := items.WhyNotLand(ctx, f.DB().SqlDB, n, hub.SyncResult{Default: result, Tip: tip}, policy)
			if reason != want || ok != (want == "") {
				rt.Fatalf("WhyNotLand(%d) = %q, %v; want %q", n, reason, ok, want)
			}

			before := len(landRequests(f.p))
			f.landOnce()
			landed := len(landRequests(f.p)) > before
			wantLanded := want == "" || syncKind == "ff_pass" && want == "the health command has not passed on "+sha7(tip)
			if landed != wantLanded {
				rt.Fatalf("item %d landed %v, want %v (WhyNotLand %q)", n, landed, wantLanded, want)
			}
			if landed && f.item(t, n).State != items.StateVerifying {
				rt.Fatalf("item %d landed but is %s", n, f.item(t, n).State)
			}
			if want == "the health command has not passed on "+sha7(tip) {
				w := f.workspaceRow(t, f.pID)
				if syncKind == "ff_pass" && w.HealthySHA != tip {
					rt.Fatalf("the health command passed on %s, but the healthy head is %s", sha7(tip), w.HealthySHA)
				}
				if syncKind == "ff_fail" && (w.State != "red" || w.HealthySHA == tip) {
					rt.Fatalf("the health command failed on %s, but the workspace is %s with the healthy head %s", sha7(tip), w.State, w.HealthySHA)
				}
			}
		})
	})

	t.Run("landing order", func(t *testing.T) {
		t.Parallel()
		f := newLandFixture(t, noTick)
		earlier := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 2, p: f.p})
		later := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 3, p: f.p})
		f.exec(t, `UPDATE outpost_items SET state = 'reviewing', landing_at = NULL WHERE number IN (?, ?)`, earlier, later)
		// The higher number moves into landing first, so it lands first.
		f.move(t, later, items.EventPassed)
		f.clock.Advance(time.Second)
		f.move(t, earlier, items.EventPassed)
		if a, b := f.item(t, later).LandingAt, f.item(t, earlier).LandingAt; a == "" || b <= a {
			t.Fatalf("landing_at %q then %q, want the moves' times in order", a, b)
		}
		// A repair item lands first, whenever it moved into landing.
		repair := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 4, p: f.p, repairOf: earlier,
			landingAt: "2099-01-01T00:00:00.000Z"})

		for range 3 {
			f.landOnce()
			// The landed item holds the landing until it is done.
			if w := f.workspaceRow(t, f.pID); w.LandingItem != 0 {
				f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = ?`, w.LandingItem)
				f.exec(t, `UPDATE outpost_workspaces SET landing_item = NULL WHERE id = ?`, f.pID)
			}
		}
		if got := landRequests(f.p); !slices.Equal(got, []int{4, 3, 2}) {
			t.Fatalf("land requests for changes %v, want 4 (repair item %d), 3 (item %d), 2 (item %d)", got, repair, later, earlier)
		}
	})

	t.Run("weak policy on github", func(t *testing.T) {
		t.Parallel()
		f := newLandFixture(t, noTick)
		g, repo, gID, _ := f.githubG(t, threeChecks[:2], true)
		n := f.landingItem(t, landing{workspace: gID, repo: repo, change: 7})
		g.AddPull("acme/g", fakegithub.Pull{Number: 7, Head: items.Branch(n), Base: "main"})
		f.landOnce()
		merges := g.RequestsTo(fakegithub.RouteMergePull)
		if len(merges) != 1 {
			t.Fatalf("%d merges of pull request 7, want 1", len(merges))
		}
		var body map[string]any
		_ = json.Unmarshal(merges[0].Body, &body)
		if body["sha"] != repo.Head(items.Branch(n)) || body["merge_method"] != "merge" {
			t.Fatalf("merge body %s, want the version's sha and merge_method merge", merges[0].Body)
		}
		if it := f.item(t, n); it.State != items.StateVerifying || it.LandedSHA != repo.Head("main") {
			t.Fatalf("item %d is %s landed at %q, want verifying at main's head %s", n, it.State, it.LandedSHA, repo.Head("main"))
		}
	})

	t.Run("an earlier item that does not wait", func(t *testing.T) {
		t.Parallel()
		f := newLandFixture(t, noTick)
		paused := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 2, p: f.p, landingAt: "2026-11-01T00:00:00.000Z"})
		f.exec(t, `UPDATE outpost_items SET hold = 'paused' WHERE number = ?`, paused)
		approving := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 3, p: f.p, landingAt: "2026-11-02T00:00:00.000Z"})
		f.openApproval(t, approving, f.c.ID)
		later := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 4, p: f.p, landingAt: "2026-11-03T00:00:00.000Z"})
		if reason, _ := items.WhyNotLand(context.Background(), f.DB().SqlDB, approving, hub.SyncResult{Default: "up_to_date",
			Tip: f.pRepo.Head("main")}, hub.Policy{Default: hub.Requirement{Checks: threeChecks}}); reason != "waiting for approval by c" {
			t.Fatalf("WhyNotLand(%d) = %q, want waiting for approval by c", approving, reason)
		}
		f.landOnce()
		if got := landRequests(f.p); !slices.Equal(got, []int{4}) {
			t.Fatalf("land requests for changes %v, want 4 (item %d) alone", got, later)
		}
	})

	t.Run("a health run that cannot run", func(t *testing.T) {
		t.Parallel()
		f := newLandFixture(t, noTick)
		healthy := f.workspaceRow(t, f.pID).HealthySHA
		tip := f.pRepo.Commit(t, "main", map[string]string{"origin.txt": "origin\n"}, "a commit of origin")
		f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "fast_forward", LocalSHA: tip, OriginSHA: tip})
		n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 2, p: f.p})
		f.local.SetUnreachable(true)
		f.landOnce()
		f.local.SetUnreachable(false)
		if w := f.workspaceRow(t, f.pID); w.HealthySHA != healthy || w.State != "green" || len(landRequests(f.p)) != 0 {
			t.Fatalf("after a health run the engine refused: %+v and %d land requests, want nothing recorded", w, len(landRequests(f.p)))
		}
		f.landOnce()
		if w := f.workspaceRow(t, f.pID); w.HealthySHA != tip || len(landRequests(f.p)) != 1 {
			t.Fatalf("at the next tick: healthy head %s and %d land requests, want %s and item %d landing", w.HealthySHA,
				len(landRequests(f.p)), tip, n)
		}
	})
}

// move moves item n by the event, on the server's clock.
func (f *fixture) move(t *testing.T, n int64, event string) {
	t.Helper()
	ctx := clock.With(context.Background(), f.clock.Now)
	if err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error { return items.Move(ctx, tx, n, event) }); err != nil {
		t.Fatalf("moving item %d by %s: %v", n, event, err)
	}
}

// openApproval raises an approval of item n to the member.
func (f *fixture) openApproval(t *testing.T, n int64, to string) {
	t.Helper()
	ctx := clock.With(context.Background(), f.clock.Now)
	if err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error {
		_, err := decisions.Create(ctx, tx, decisions.New{Kind: "approval", ItemRef: items.Ref(n), Title: "Approve item",
			Body: "It touches a protected path.", To: to})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLand_FastForwardedTip(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t)

	// A fast-forward to a tip the health command has not passed on: it
	// runs once there, and the landing follows.
	t2 := f.pRepo.Commit(t, "main", map[string]string{"t2.txt": "t2\n"}, "t2")
	f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "fast_forward", LocalSHA: t2, OriginSHA: t2})
	first := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 2, p: f.p})
	eventually(t, 30*time.Second, "the first item lands", func() bool { return slices.Equal(landRequests(f.p), []int{2}) })
	if w := f.workspaceRow(t, f.pID); w.HealthySHA != t2 {
		t.Fatalf("the healthy head is %s, want t2 %s", w.HealthySHA, t2)
	}
	if runs := occurrences(f.pHealth.runs(), t2); runs != 1 {
		t.Fatalf("the health command ran %d times on t2, want once", runs)
	}

	// A second landing on the same tip runs no health command.
	f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = ?`, first)
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = NULL WHERE id = ?`, f.pID)
	second := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 3, p: f.p})
	eventually(t, 30*time.Second, "the second item lands", func() bool { return slices.Equal(landRequests(f.p), []int{2, 3}) })
	if runs := occurrences(f.pHealth.runs(), t2); runs != 1 {
		t.Fatalf("the health command ran %d times on t2, want once", runs)
	}

	// A failing tip turns the workspace red and lands nothing.
	f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = ?`, second)
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = NULL WHERE id = ?`, f.pID)
	t3 := f.pRepo.Commit(t, "main", map[string]string{"t3.txt": "t3\n"}, "t3")
	f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "fast_forward", LocalSHA: t3, OriginSHA: t3})
	f.pHealth.push(t, 1, "3 tests failed\n")
	third := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 4, p: f.p})
	eventually(t, 30*time.Second, "the workspace is red", func() bool { return f.workspaceRow(t, f.pID).State == "red" })
	if w := f.workspaceRow(t, f.pID); w.Reason != "health failed on "+sha7(t3)+": exit code 1\n3 tests failed" {
		t.Fatalf("the workspace is red for %q", w.Reason)
	}
	open := f.openAdminDecisions(t, third, "main_red")
	if len(open) != 2 || open[f.admin.ID] == nil || open[f.y.ID] == nil {
		t.Fatalf("open main_red decisions %v, want one to each of X and Y", open)
	}
	var title, body string
	if err := f.DB().SqlDB.QueryRow(`SELECT text, body FROM outpost_asks WHERE kind = 'main_red' AND to_id = ?`, f.y.ID).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(title+body, t3) && !strings.Contains(title+body, sha7(t3)) {
		t.Fatalf("the main_red decision %q %q does not name t3", title, body)
	}
	time.Sleep(200 * time.Millisecond)
	if got := landRequests(f.p); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("land requests %v on a red workspace", got)
	}

	// Resume runs the health command on the tip again: green when it
	// passes, and the item lands.
	if r := f.answerAs(t, f.admin, third, "main_red", "resume"); r.Status != http.StatusOK {
		t.Fatalf("resuming: %d %s", r.Status, r.Body)
	}
	eventually(t, 30*time.Second, "the workspace is green", func() bool { return f.workspaceRow(t, f.pID).State == "green" })
	if w := f.workspaceRow(t, f.pID); w.HealthySHA != t3 {
		t.Fatalf("the healthy head is %s after the resume, want t3", w.HealthySHA)
	}
	if open := f.openAdminDecisions(t, third, "main_red"); len(open) != 0 {
		t.Fatalf("main_red decisions still open after X's answer: %v", open)
	}
	eventually(t, 30*time.Second, "the third item lands", func() bool { return slices.Equal(landRequests(f.p), []int{2, 3, 4}) })
}

// occurrences counts s in list.
func occurrences(list []string, s string) int {
	n := 0
	for _, e := range list {
		if e == s {
			n++
		}
	}
	return n
}

func TestLand_PolicyChanged(t *testing.T) {
	t.Parallel()
	t.Run("parley", func(t *testing.T) {
		t.Parallel()
		testPolicyChangedOnParley(t)
	})
	t.Run("github", func(t *testing.T) {
		t.Parallel()
		testPolicyChangedOnGitHub(t)
	})
}

func testPolicyChangedOnParley(t *testing.T) {
	f := newLandFixture(t)
	f.p.SetPolicy("p", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: threeChecks[:2], FreshChecks: true}})
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 2, p: f.p})

	eventually(t, 30*time.Second, "the workspace is held", func() bool { return f.workspaceRow(t, f.pID).State == "held" })
	open := f.openAdminDecisions(t, n, "policy")
	if len(open) != 2 || !slices.Equal(open[f.admin.ID], []string{"adopt", "recheck"}) || !slices.Equal(open[f.y.ID], []string{"adopt", "recheck"}) {
		t.Fatalf("open policy decisions %v, want one to each of X and Y offering adopt and recheck", open)
	}
	if got := landRequests(f.p); len(got) != 0 {
		t.Fatalf("land requests %v with the policy lacking outpost-release", got)
	}

	// A recheck with the policy unchanged: still held, and asked again.
	if r := f.answerAs(t, f.admin, n, "policy", "recheck"); r.Status != http.StatusOK {
		t.Fatalf("answering recheck: %d %s", r.Status, r.Body)
	}
	eventually(t, 30*time.Second, "a new policy decision", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'policy' AND item_ref = ?`, items.Ref(n)) == 4
	})
	if f.workspaceRow(t, f.pID).State != "held" {
		t.Fatalf("the workspace is %s after a recheck of an unchanged policy, want held", f.workspaceRow(t, f.pID).State)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'policy' AND item_ref = ? AND state = 'cancelled'
		AND to_id = ?`, items.Ref(n), f.y.ID); c != 1 {
		t.Fatalf("Y's first policy decision: %d cancelled, want 1", c)
	}
	if open := f.openAdminDecisions(t, n, "policy"); len(open) != 2 {
		t.Fatalf("open policy decisions %v after the recheck, want one to each Admin", open)
	}

	// Adopt writes the checks into the policy: green, and the item lands.
	if r := f.answerAs(t, f.y, n, "policy", "adopt"); r.Status != http.StatusOK {
		t.Fatalf("answering adopt: %d %s", r.Status, r.Body)
	}
	eventually(t, 30*time.Second, "the item lands", func() bool { return slices.Equal(landRequests(f.p), []int{2}) })
	if got := f.p.Policy("p").Default.Checks; !slices.Equal(got, threeChecks) {
		t.Fatalf("the policy requires %v after adopt, want the three checks", got)
	}
	if w := f.workspaceRow(t, f.pID); w.State != "green" {
		t.Fatalf("the workspace is %s after adopt, want green", w.State)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'policy' AND item_ref = ? AND state = 'cancelled'
		AND to_id = ?`, items.Ref(n), f.admin.ID); c != 1 {
		t.Fatalf("X's second policy decision: %d cancelled after Y's answer, want 1", c)
	}
}

func testPolicyChangedOnGitHub(t *testing.T) {
	f := newLandFixture(t)
	_, repo, gID, _ := f.githubG(t, threeChecks[:2], false)
	n := f.landingItem(t, landing{workspace: gID, repo: repo, change: 7})
	eventually(t, 30*time.Second, "the workspace is held", func() bool { return f.workspaceRow(t, gID).State == "held" })
	open := f.openAdminDecisions(t, n, "policy")
	if len(open) != 2 || !slices.Equal(open[f.admin.ID], []string{"recheck"}) || !slices.Equal(open[f.y.ID], []string{"recheck"}) {
		t.Fatalf("open policy decisions %v on github, want one to each of X and Y offering recheck alone", open)
	}
	if r := f.answerAs(t, f.y, n, "policy", "recheck"); r.Status != http.StatusOK {
		t.Fatalf("answering recheck: %d %s", r.Status, r.Body)
	}
	eventually(t, 30*time.Second, "a new policy decision", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'policy' AND item_ref = ?`, items.Ref(n)) == 4
	})
	if w := f.workspaceRow(t, gID); w.State != "held" {
		t.Fatalf("the workspace is %s after a recheck of the protection lacking a check, want held", w.State)
	}
}
