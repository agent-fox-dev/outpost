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
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegitlab"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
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
				// A paused item holding the landing: nothing of the pass
				// moves it on.
				other = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: change, p: f.p})
				f.exec(t, `UPDATE outpost_items SET hold = 'paused' WHERE number = ?`, other)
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
	// runs once there, and the landing follows; the attempt fails once,
	// and the next tick on the same tip runs no health command.
	t2 := f.pRepo.Commit(t, "main", map[string]string{"t2.txt": "t2\n"}, "t2")
	f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "fast_forward", LocalSHA: t2, OriginSHA: t2})
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandFailed})
	first := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 2, p: f.p})
	eventually(t, 30*time.Second, "the first attempt", func() bool { return slices.Equal(landRequests(f.p), []int{2}) })
	if w := f.workspaceRow(t, f.pID); w.HealthySHA != t2 {
		t.Fatalf("the healthy head is %s, want t2 %s", w.HealthySHA, t2)
	}
	// The next attempt is a tick after the first one's record.
	eventually(t, 30*time.Second, "the first attempt is recorded", func() bool { return len(f.lands(t, first)) == 1 })
	f.clock.Advance(time.Second)
	eventually(t, 30*time.Second, "the first item lands", func() bool { return f.item(t, first).State != items.StateLanding })
	if got := landRequests(f.p); !slices.Equal(got, []int{2, 2}) {
		t.Fatalf("land requests %v, want two of change 2", got)
	}
	if runs := occurrences(f.pHealth.runs(), t2); runs != 1 {
		t.Fatalf("the health command ran %d times on t2, want once", runs)
	}

	// A failing tip turns the workspace red and lands nothing.
	eventually(t, 30*time.Second, "the first item is verified", func() bool { return f.item(t, first).State == items.StatePublishing })
	f.finish(t, first)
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
	if got := landRequests(f.p); !slices.Equal(got, []int{2, 2}) {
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
	eventually(t, 30*time.Second, "the third item lands", func() bool { return slices.Equal(landRequests(f.p), []int{2, 2, 4}) })
	eventually(t, 30*time.Second, "the third item is done", func() bool { return f.item(t, third).State == items.StateDone })

	// A tip another sync fast-forwarded to, which this sync finds up to
	// date, is checked all the same.
	t4 := f.pRepo.Commit(t, "main", map[string]string{"t4.txt": "t4\n"}, "t4")
	f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "up_to_date", LocalSHA: t4, OriginSHA: t4})
	f.pHealth.push(t, 1, "t4 broke\n")
	fourth := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 8, p: f.p})
	eventually(t, 30*time.Second, "the workspace is red for t4", func() bool { return f.workspaceRow(t, f.pID).State == "red" })
	if w := f.workspaceRow(t, f.pID); !strings.HasPrefix(w.Reason, "health failed on "+sha7(t4)) {
		t.Fatalf("the workspace is red for %q, want t4's failure", w.Reason)
	}
	time.Sleep(200 * time.Millisecond)
	if got := landRequests(f.p); !slices.Equal(got, []int{2, 2, 4}) {
		t.Fatalf("land requests %v, want none of item %d on an unchecked tip", got, fourth)
	}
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
	t.Run("gitlab", func(t *testing.T) {
		t.Parallel()
		testPolicyChangedOnGitLab(t)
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

// testPolicyChangedOnGitLab: a project that stopped merging with merge
// commits after its weak policy was accepted holds the workspace with
// that reason, before any merge.
func testPolicyChangedOnGitLab(t *testing.T) {
	f := newLandFixture(t)
	l, repo, lID := f.gitlabL(t)
	l.SetMergeMethod("grp/l", "ff")
	n := f.landingItem(t, landing{workspace: lID, repo: repo, change: 7})
	eventually(t, 30*time.Second, "the workspace is held", func() bool { return f.workspaceRow(t, lID).State == "held" })
	if w := f.workspaceRow(t, lID); w.Reason != "GitLab project must use merge commits" {
		t.Fatalf("the workspace is held for %q, want the merge method", w.Reason)
	}
	open := f.openAdminDecisions(t, n, "policy")
	if len(open) != 2 || !slices.Equal(open[f.admin.ID], []string{"recheck"}) || !slices.Equal(open[f.y.ID], []string{"recheck"}) {
		t.Fatalf("open policy decisions %v on gitlab, want one to each of X and Y offering recheck alone", open)
	}
	if got := l.RequestsTo(fakegitlab.RouteMergeMR); len(got) != 0 {
		t.Fatalf("merge requests %+v while the project fast-forwards", got)
	}
}

// finish ends the landed item n, as its publishing would, releasing the
// workspace's landing.
func (f *fixture) finish(t *testing.T, n int64) {
	t.Helper()
	f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = ?`, n)
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = NULL WHERE landing_item = ?`, n)
}

// storedFindings are item n's findings the next rework is given.
func (f *fixture) storedFindings(t *testing.T, n int64) []items.Finding {
	t.Helper()
	var raw sql.NullString
	if err := f.DB().SqlDB.QueryRow(`SELECT findings FROM outpost_items WHERE number = ?`, n).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var out []items.Finding
	if raw.Valid {
		_ = json.Unmarshal([]byte(raw.String), &out)
	}
	return out
}

// landAttempt is a row of GET /items/:n/lands.
type landAttempt struct {
	ItemNumber int64  `json:"item_number"`
	Version    int    `json:"version"`
	Attempt    int    `json:"attempt"`
	Result     string `json:"result"`
	Reason     string `json:"reason"`
	CreatedAt  string `json:"created_at"`
}

// lands reads item n's land attempts as A.
func (f *fixture) lands(t *testing.T, n int64) []landAttempt {
	t.Helper()
	r := f.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/items/%d/lands", n), f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET lands of item %d: %d %s", n, r.Status, r.Body)
	}
	var out []landAttempt
	r.JSON(t, &out)
	return out
}

// nextVersion commits on item n's branch and stores the version after
// its last at that head, the gate and the review passed (the change's
// next version on Parley), the item back at landing.
func (f *fixture) nextVersion(t *testing.T, n int64, repo interface {
	Commit(testing.TB, string, map[string]string, string) string
}, parley bool, files map[string]string) string {
	t.Helper()
	head := repo.Commit(t, items.Branch(n), files, "rework")
	var v int
	if err := f.DB().SqlDB.QueryRow(`SELECT MAX(version) + 1 FROM outpost_item_versions WHERE item_number = ?`, n).Scan(&v); err != nil {
		t.Fatal(err)
	}
	var hubVersion any
	if parley {
		hubVersion = v
	}
	f.exec(t, `INSERT INTO outpost_item_versions (item_number, version, sha, hub_version, gate, review, created_at)
		VALUES (?, ?, ?, ?, 'passed', 'passed', '2026-12-01T00:00:00.000Z')`, n, v, head, hubVersion)
	f.exec(t, `UPDATE outpost_items SET state = 'landing', step_due = '' WHERE number = ?`, n)
	return head
}

// parents are the parents of the commit in the bare repository.
func parents(t *testing.T, dir, commit string) []string {
	t.Helper()
	cmd := exec.Command("git", "rev-list", "--parents", "-n", "1", commit)
	cmd.Dir, cmd.Env = dir, gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-list %s: %v", commit, err)
	}
	return strings.Fields(string(out))[1:]
}

func TestLand_PerHub(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)

	// Parley: outpost-release passed on the version, then the land of
	// exactly that version, polled while it runs.
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandRunning})
	f.landOnce()
	var seen []string
	for _, r := range f.p.Requests() {
		switch r.Route {
		case fakeparley.RoutePutCheck, fakeparley.RouteLand, fakeparley.RouteLandStatus:
			seen = append(seen, r.Route)
		}
	}
	if !slices.Equal(seen, []string{fakeparley.RoutePutCheck, fakeparley.RouteLand, fakeparley.RouteLandStatus}) {
		t.Fatalf("parley requests %v, want the check, the land and its read", seen)
	}
	put := f.p.RequestsTo(fakeparley.RoutePutCheck)[0]
	var check map[string]any
	_ = json.Unmarshal(put.Body, &check)
	if !strings.HasSuffix(put.Path, "/changes/5/checks/outpost-release") || check["status"] != "passed" || check["version"] != float64(1) {
		t.Fatalf("check report %s %s, want outpost-release passed on version 1 of change 5", put.Path, put.Body)
	}
	land := f.p.RequestsTo(fakeparley.RouteLand)[0]
	if !strings.HasSuffix(land.Path, "/changes/5/land") || land.Query != "wait=60" || string(land.Body) != `{"expected_version":1}` {
		t.Fatalf("land request %s?%s %s, want change 5 with wait=60 and expected_version 1", land.Path, land.Query, land.Body)
	}
	if it := f.item(t, n); it.State != items.StateVerifying || it.LandedSHA != f.pRepo.Head("main") {
		t.Fatalf("item %d is %s landed at %q, want verifying at main's head %s", n, it.State, it.LandedSHA, f.pRepo.Head("main"))
	}
	if p := parents(t, f.pRepo.Dir, f.pRepo.Head("main")); len(p) != 2 || p[1] != f.pRepo.Head(items.Branch(n)) {
		t.Fatalf("main's head has parents %v, want the version second", p)
	}
	found := false
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, n) {
		found = found || e["from"] == "landing" && e["to"] == "verifying" && e["event"] == "landed"
	}
	if !found {
		t.Fatalf("no item.state event of the landing: %v", f.itemEvents(t, f.a.ID, items.EventTypeState, n))
	}

	// GitHub: a success status of outpost-release on the version's sha,
	// then the merge of exactly that sha.
	g, gRepo, gID, _ := f.githubG(t, threeChecks, false)
	n = f.landingItem(t, landing{workspace: gID, repo: gRepo, change: 7})
	sha := gRepo.Head(items.Branch(n))
	g.AddPull("acme/g", fakegithub.Pull{Number: 7, Head: items.Branch(n), Base: "main"})
	f.landOnce()
	statuses := g.RequestsTo(fakegithub.RouteCreateStatus)
	merges := g.RequestsTo(fakegithub.RouteMergePull)
	if len(statuses) != 1 || len(merges) != 1 {
		t.Fatalf("%d statuses and %d merges, want one each", len(statuses), len(merges))
	}
	var status map[string]any
	_ = json.Unmarshal(statuses[0].Body, &status)
	if !strings.HasSuffix(statuses[0].Path, "/statuses/"+sha) || status["context"] != "outpost-release" || status["state"] != "success" {
		t.Fatalf("status %s %s, want outpost-release success on %s", statuses[0].Path, statuses[0].Body, sha)
	}
	var merge map[string]any
	_ = json.Unmarshal(merges[0].Body, &merge)
	if !strings.HasSuffix(merges[0].Path, "/pulls/7/merge") || merge["sha"] != sha || merge["merge_method"] != "merge" {
		t.Fatalf("merge %s %s, want pull request 7 at %s with merge_method merge", merges[0].Path, merges[0].Body, sha)
	}
	if it := f.item(t, n); it.State != items.StateVerifying || it.LandedSHA != gRepo.Head("main") {
		t.Fatalf("item %d is %s landed at %q, want verifying at the merge %s", n, it.State, it.LandedSHA, gRepo.Head("main"))
	}

	// Git: a merge commit of the version, not of the branch's later head.
	qRepo, qID, _ := f.gitQ(t)
	n = f.landingItem(t, landing{workspace: qID, repo: qRepo})
	version := qRepo.Head(items.Branch(n))
	qRepo.Commit(t, items.Branch(n), map[string]string{"later.txt": "later\n"}, "a later commit")
	f.landOnce()
	head := qRepo.Head("main")
	if p := parents(t, qRepo.Dir, head); len(p) != 2 || p[1] != version {
		t.Fatalf("main's head %s has parents %v, want the version %s second", head, p, version)
	}
	if it := f.item(t, n); it.State != items.StateVerifying || it.LandedSHA != head {
		t.Fatalf("item %d is %s landed at %q, want verifying at %s", n, it.State, it.LandedSHA, head)
	}
}

func TestLand_Conflict(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)

	// Parley: a conflict reworks the item with a conflict finding.
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandConflict, Message: "main moved under the change"})
	f.landOnce()
	attempts := f.lands(t, n)
	if len(attempts) != 1 || attempts[0].Result != "conflict" || attempts[0].Reason == "" {
		t.Fatalf("land attempts %+v, want one conflict with its reason", attempts)
	}
	want := []items.Finding{{ID: "C1-1", Source: "conflict", Text: "landing conflicts with main", Output: attempts[0].Reason}}
	if it := f.item(t, n); it.State != items.StateImplementing || it.StepDue != items.StepRework || it.Conflicts != 1 ||
		!slices.Equal(f.storedFindings(t, n), want) {
		t.Fatalf("item %d is %s, step %q, %d conflicts, findings %+v; want a rework with %+v", n, it.State, it.StepDue,
			it.Conflicts, f.storedFindings(t, n), want)
	}
	if !strings.Contains(attempts[0].Reason, "main moved under the change") {
		t.Fatalf("the conflict's reason %q does not hold the hub's message", attempts[0].Reason)
	}

	// The reworked version conflicts again: the owner is asked instead.
	f.nextVersion(t, n, f.pRepo, true, map[string]string{"rework.txt": "rework\n"})
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandConflict})
	f.clock.Advance(time.Minute)
	f.landOnce()
	if open := f.openAdminDecisions(t, n, "conflict"); len(open) != 1 || !slices.Equal(open[f.a.ID], []string{"retry", "abandon", "take_over"}) {
		t.Fatalf("open conflict decisions %v, want one to A offering retry, abandon, take_over", open)
	}
	if it := f.item(t, n); it.State != items.StateLanding || it.StepDue != "" || it.Conflicts != 2 {
		t.Fatalf("item %d is %s, step %q, %d conflicts; want landing with no rework and 2 conflicts", n, it.State, it.StepDue, it.Conflicts)
	}
	// While the decision is open, nothing is attempted.
	f.clock.Advance(time.Minute)
	f.landOnce()
	if got := len(landRequests(f.p)); got != 2 {
		t.Fatalf("%d land requests with the conflict decision open, want 2", got)
	}
	// Retry: a new attempt, which lands and clears the count.
	if r := f.answerAs(t, f.a, n, "conflict", "retry"); r.Status != http.StatusOK {
		t.Fatalf("retry: %d %s", r.Status, r.Body)
	}
	f.clock.Advance(time.Minute)
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateVerifying || it.Conflicts != 0 {
		t.Fatalf("item %d is %s with %d conflicts after the retry, want verifying with none", n, it.State, it.Conflicts)
	}
	f.finish(t, n)

	// GitHub: a 405 is a conflict; a version landing after it resets the
	// count.
	g, gRepo, gID, _ := f.githubG(t, threeChecks, false)
	n = f.landingItem(t, landing{workspace: gID, repo: gRepo, change: 7})
	g.AddPull("acme/g", fakegithub.Pull{Number: 7, Head: items.Branch(n), Base: "main"})
	g.SetError(fakegithub.RouteMergePull, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateImplementing || it.Conflicts != 1 || len(f.storedFindings(t, n)) != 1 ||
		f.storedFindings(t, n)[0].ID != "C1-1" {
		t.Fatalf("item %d is %s with %d conflicts and findings %+v after a 405, want a conflict's rework", n, it.State,
			it.Conflicts, f.storedFindings(t, n))
	}
	g.SetError(fakegithub.RouteMergePull, 0, "")
	f.nextVersion(t, n, gRepo, false, map[string]string{"rework.txt": "rework\n"})
	f.clock.Advance(time.Minute)
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateVerifying || it.Conflicts != 0 {
		t.Fatalf("item %d is %s with %d conflicts, want verifying with the count reset", n, it.State, it.Conflicts)
	}

	// Git: a merge that conflicts is aborted and is a conflict; a refused
	// push is a failure.
	qRepo, qID, _ := f.gitQ(t)
	n = f.landingItem(t, landing{workspace: qID, repo: qRepo, files: map[string]string{"README.md": "the item's\n"}})
	main := qRepo.Commit(t, "main", map[string]string{"README.md": "main's\n"}, "main moves")
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateImplementing || it.Conflicts != 1 || qRepo.Head("main") != main {
		t.Fatalf("item %d is %s with %d conflicts, main at %s; want a conflict's rework and main unchanged", n, it.State,
			it.Conflicts, qRepo.Head("main"))
	}
	n = f.landingItem(t, landing{workspace: qID, repo: qRepo})
	gitrepo.RefusePushes(qRepo.Dir, true)
	f.landOnce()
	gitrepo.RefusePushes(qRepo.Dir, false)
	attempts = f.lands(t, n)
	if it := f.item(t, n); it.State != items.StateLanding || it.LandFailures != 1 || it.Conflicts != 0 ||
		len(attempts) != 1 || attempts[0].Result != "failed" || qRepo.Head("main") != main {
		t.Fatalf("item %d is %s, %d failures, %d conflicts, attempts %+v; want a failure, still landing", n, it.State,
			it.LandFailures, it.Conflicts, attempts)
	}
}

func TestLand_Approval(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	for _, rule := range []map[string]any{{"glob": "docs/**", "approver": f.b.ID}, {"glob": "ops/**", "approver": f.c.ID}} {
		if r := f.Do(t, http.MethodPost, "/api/v1/workspaces/p/protected", f.admin.Key, rule); r.Status != http.StatusCreated {
			t.Fatalf("protecting %s: %d %s", rule["glob"], r.Status, r.Body)
		}
	}
	change := 4
	item := func(files map[string]string) int64 {
		change++
		// Each item's files differ from what main holds.
		own := map[string]string{}
		for name, content := range files {
			own[name] = fmt.Sprintf("%s%d\n", content, change)
		}
		return f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: change, p: f.p, files: own})
	}
	docs := map[string]string{"docs/a.md": "a\n"}
	sync := hub.SyncResult{Default: "up_to_date"}
	policy := hub.Policy{Default: hub.Requirement{Checks: threeChecks}}
	approvalTo := func(n int64, m member) string {
		var body string
		if err := f.DB().SqlDB.QueryRow(`SELECT body FROM outpost_asks WHERE kind = 'approval' AND item_ref = ? AND to_id = ?
			AND state = 'open'`, items.Ref(n), m.ID).Scan(&body); err != nil {
			t.Fatalf("no open approval of item %d to %s: %v", n, m.Login, err)
		}
		return body
	}

	// Approved: it lands.
	n := item(docs)
	f.landOnce()
	if body := approvalTo(n, f.b); !strings.Contains(body, "docs/a.md") {
		t.Fatalf("the approval %q does not name docs/a.md", body)
	}
	sync.Tip = f.pRepo.Head("main")
	if reason, _ := items.WhyNotLand(context.Background(), f.DB().SqlDB, n, sync, policy); reason != "waiting for approval by b" {
		t.Fatalf("WhyNotLand = %q, want waiting for approval by b", reason)
	}
	f.landOnce()
	if got := landRequests(f.p); len(got) != 0 {
		t.Fatalf("land requests %v before the approval", got)
	}
	if r := f.answerAs(t, f.b, n, "approval", "approve"); r.Status != http.StatusOK {
		t.Fatalf("approve: %d %s", r.Status, r.Body)
	}
	f.landOnce()
	if got := landRequests(f.p); !slices.Equal(got, []int{change}) {
		t.Fatalf("land requests %v after the approval, want change %d", got, change)
	}
	f.finish(t, n)

	// Rejected: a rework with the comment as a person's finding; the
	// next version asks again.
	n = item(docs)
	f.landOnce()
	var id string
	if err := f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_asks WHERE kind = 'approval' AND item_ref = ? AND state = 'open'`,
		items.Ref(n)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", f.b.Key, map[string]any{"option": "reject", "comment": "not yet"}); r.Status != http.StatusOK {
		t.Fatalf("reject: %d %s", r.Status, r.Body)
	}
	want := []items.Finding{{ID: "P1", Source: "person", Text: "not yet"}}
	if it := f.item(t, n); it.State != items.StateImplementing || it.StepDue != items.StepRework || !slices.Equal(f.storedFindings(t, n), want) {
		t.Fatalf("item %d is %s, step %q, findings %+v; want a rework with %+v", n, it.State, it.StepDue, f.storedFindings(t, n), want)
	}
	f.nextVersion(t, n, f.pRepo, true, map[string]string{"docs/a.md": "b\n"})
	f.landOnce()
	approvalTo(n, f.b)
	f.exec(t, `UPDATE outpost_items SET state = 'abandoned' WHERE number = ?`, n)

	// Abandoned.
	n = item(docs)
	f.landOnce()
	if r := f.answerAs(t, f.b, n, "approval", "abandon"); r.Status != http.StatusOK {
		t.Fatalf("abandon: %d %s", r.Status, r.Body)
	}
	if it := f.item(t, n); it.State != items.StateAbandoned {
		t.Fatalf("item %d is %s, want abandoned", n, it.State)
	}

	// No protected path: no approval.
	n = item(map[string]string{"internal/a.go": "package a\n"})
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateVerifying || f.decisionsOf(t, n, "approval") != 0 {
		t.Fatalf("item %d is %s with %d approvals, want it landed with none", n, it.State, f.decisionsOf(t, n, "approval"))
	}
	f.finish(t, n)

	// Two approvers: it lands only after both.
	n = item(map[string]string{"docs/a.md": "c\n", "ops/x": "x\n"})
	f.landOnce()
	approvalTo(n, f.b)
	approvalTo(n, f.c)
	if r := f.answerAs(t, f.b, n, "approval", "approve"); r.Status != http.StatusOK {
		t.Fatalf("approve: %d %s", r.Status, r.Body)
	}
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateLanding {
		t.Fatalf("item %d is %s with C's approval open, want landing", n, it.State)
	}
	if r := f.answerAs(t, f.c, n, "approval", "approve"); r.Status != http.StatusOK {
		t.Fatalf("approve: %d %s", r.Status, r.Body)
	}
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateVerifying {
		t.Fatalf("item %d is %s after both approvals, want verifying", n, it.State)
	}
	f.finish(t, n)

	// B's reject cancels C's open approval.
	n = item(map[string]string{"docs/a.md": "d\n", "ops/x": "y\n"})
	f.landOnce()
	if r := f.answerAs(t, f.b, n, "approval", "reject"); r.Status != http.StatusOK {
		t.Fatalf("reject: %d %s", r.Status, r.Body)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'approval' AND item_ref = ? AND to_id = ? AND state = 'cancelled'`,
		items.Ref(n), f.c.ID); c != 1 {
		t.Fatalf("C's approval: %d cancelled after B's reject, want 1", c)
	}
}

func TestLand_Failed(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	failed := fakeparley.LandAnswer{Kind: fakeparley.LandFailed, Message: "the landing workers are down"}
	f.p.QueueLand("p", failed, failed, failed, failed)

	// One attempt per tick: none while the clock stands still.
	f.landOnce()
	f.landOnce()
	if got := f.lands(t, n); len(got) != 1 || got[0].Result != "failed" || !strings.Contains(got[0].Reason, "the landing workers are down") {
		t.Fatalf("attempts %+v, want one failed with the hub's message", got)
	}
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateLanding || it.LandFailures != 2 {
		t.Fatalf("item %d is %s with %d failures, want landing with 2", n, it.State, it.LandFailures)
	}

	// The count survives a restart; the third failure raises origin.
	f.Server = f.Restart(t, servertest.WithEngine(f.local), servertest.WithClock(f.clock), noTick)
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	open := f.openAdminDecisions(t, n, "origin")
	if len(open) != 2 || !slices.Equal(open[f.admin.ID], []string{"retry"}) || !slices.Equal(open[f.y.ID], []string{"retry"}) {
		t.Fatalf("open origin decisions %v, want one to each of X and Y offering retry", open)
	}
	var body string
	if err := f.DB().SqlDB.QueryRow(`SELECT body FROM outpost_asks WHERE kind = 'origin' AND to_id = ?`, f.y.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if strings.Count(body, "the landing workers are down") != 3 {
		t.Fatalf("the origin decision %q does not give the three reasons", body)
	}
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	if got := len(f.lands(t, n)); got != 3 {
		t.Fatalf("%d attempts with origin open, want 3", got)
	}

	// Retry restarts the count: a fourth failure counts from 1, and the
	// next attempt lands.
	if r := f.answerAs(t, f.admin, n, "origin", "retry"); r.Status != http.StatusOK {
		t.Fatalf("retry: %d %s", r.Status, r.Body)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'origin' AND to_id = ? AND state = 'cancelled'`, f.y.ID); c != 1 {
		t.Fatalf("Y's origin decision: %d cancelled after X's retry, want 1", c)
	}
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	if it := f.item(t, n); it.LandFailures != 1 || f.decisionsOf(t, n, "origin") != 2 {
		t.Fatalf("item %d has %d failures and %d origin decisions after the retry's failure, want 1 and 2", n, it.LandFailures,
			f.decisionsOf(t, n, "origin"))
	}
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	got := f.lands(t, n)
	var results []string
	for i, a := range got {
		results = append(results, a.Result)
		if a.ItemNumber != n || a.Version != 1 || a.Attempt != i+1 || a.CreatedAt == "" {
			t.Fatalf("attempt %d is %+v", i+1, a)
		}
	}
	if !slices.Equal(results, []string{"failed", "failed", "failed", "failed", "landed"}) {
		t.Fatalf("attempts %v, want four failures and the landing", results)
	}
	if it := f.item(t, n); it.State != items.StateVerifying || it.LandFailures != 0 {
		t.Fatalf("item %d is %s with %d failures, want verifying with none", n, it.State, it.LandFailures)
	}
	f.finish(t, n)

	// Two failures then a landing raise nothing.
	n = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 6, p: f.p})
	f.p.QueueLand("p", failed, failed)
	for range 3 {
		f.clock.Advance(items.ItemTick)
		f.landOnce()
	}
	if it := f.item(t, n); it.State != items.StateVerifying || f.decisionsOf(t, n, "origin") != 0 {
		t.Fatalf("item %d is %s with %d origin decisions, want it landed with none", n, it.State, f.decisionsOf(t, n, "origin"))
	}
	f.finish(t, n)

	// A landing whose answer is lost has landed: the attempt finds the
	// change landed and records it.
	n = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 8, p: f.p})
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandLost})
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	if it := f.item(t, n); it.State != items.StateVerifying || it.LandedSHA != f.pRepo.Head("main") {
		t.Fatalf("item %d is %s at %q after a lost answer, want verifying at main's head %s", n, it.State, it.LandedSHA, f.pRepo.Head("main"))
	}
	if got := f.lands(t, n); len(got) != 1 || got[0].Result != "landed" {
		t.Fatalf("attempts %+v after a lost answer, want one landed", got)
	}
	f.finish(t, n)

	// A conflict ends a row of failures.
	n = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 9, p: f.p})
	f.p.QueueLand("p", failed, failed, fakeparley.LandAnswer{Kind: fakeparley.LandConflict})
	for range 3 {
		f.clock.Advance(items.ItemTick)
		f.landOnce()
	}
	if it := f.item(t, n); it.State != items.StateImplementing || it.LandFailures != 0 || it.Conflicts != 1 {
		t.Fatalf("item %d is %s with %d failures and %d conflicts, want implementing with none and one", n, it.State,
			it.LandFailures, it.Conflicts)
	}

	// A policy the hub says blocks the landing holds the workspace.
	n = f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 7, p: f.p})
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandBlocked})
	f.clock.Advance(items.ItemTick)
	f.landOnce()
	if w := f.workspaceRow(t, f.pID); w.State != "held" || len(f.openAdminDecisions(t, n, "policy")) != 2 {
		t.Fatalf("after policy_blocked the workspace is %s with policy decisions %v, want held and one to each Admin",
			w.State, f.openAdminDecisions(t, n, "policy"))
	}
	if got := f.lands(t, n); len(got) != 1 || got[0].Result != "policy_blocked" {
		t.Fatalf("attempts %+v, want one policy_blocked", got)
	}
}

// landNow posts item n's land as the member.
func (f *fixture) landNow(t *testing.T, m member, n int64) *servertest.Response {
	t.Helper()
	return f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/land", m.Key, nil)
}

func TestLand_Now(t *testing.T) {
	t.Parallel()
	// The loop runs only when woken.
	f := newLandFixture(t, servertest.WithOptions(func(o *server.Options) { o.ItemTick = time.Hour }))
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	cancelAsks := func() { f.exec(t, `UPDATE outpost_asks SET state = 'cancelled' WHERE state = 'open'`) }

	f.exec(t, `UPDATE outpost_workspaces SET state = 'red' WHERE id = ?`, f.pID)
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "workspace p is red")
	f.exec(t, `UPDATE outpost_workspaces SET state = 'green' WHERE id = ?`, f.pID)

	f.exec(t, `UPDATE outpost_items SET hold = 'paused' WHERE number = ?`, n)
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "item is paused")
	f.exec(t, `UPDATE outpost_items SET hold = '' WHERE number = ?`, n)

	f.exec(t, `UPDATE outpost_workspaces SET paused = 1 WHERE id = ?`, f.pID)
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "workspace p is paused")
	f.exec(t, `UPDATE outpost_workspaces SET paused = 0 WHERE id = ?`, f.pID)

	// The route reads the policy itself; the pass then holds the
	// workspace.
	f.p.SetPolicy("p", fakeparley.Policy{Revision: 2, Default: fakeparley.Requirement{Checks: threeChecks[:2], FreshChecks: true}})
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "policy no longer requires outpost-release")
	f.landOnce()
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "workspace p is held")
	f.p.SetPolicy("p", fakeparley.Policy{Revision: 3, Default: fakeparley.Requirement{Checks: threeChecks, FreshChecks: true}})
	f.exec(t, `UPDATE outpost_workspaces SET state = 'green', state_reason = '' WHERE id = ?`, f.pID)
	cancelAsks()

	other := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 6, p: f.p})
	f.exec(t, `UPDATE outpost_items SET hold = 'paused' WHERE number = ?`, other)
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = ? WHERE id = ?`, other, f.pID)
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, fmt.Sprintf("item %d is landing", other))
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = NULL WHERE id = ?`, f.pID)

	// The route syncs itself; the pass then asks origin.
	f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "diverged", LocalSHA: f.pRepo.Head("main"), OriginSHA: "0abc"})
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "origin has diverged")
	f.landOnce()
	wantError(t, f.landNow(t, f.a, n), http.StatusConflict, "waiting for the origin decision")
	f.p.SetSync("p")
	cancelAsks()

	wantError(t, f.landNow(t, f.c, n), http.StatusForbidden, items.MsgOwnerOrAdmin)
	if len(landRequests(f.p)) != 0 {
		t.Fatalf("land requests %v before an item could land", landRequests(f.p))
	}

	// It may land: 202 with the item, and the landing within a tick.
	r := f.landNow(t, f.a, n)
	var v itemView
	r.JSON(t, &v)
	if r.Status != http.StatusAccepted || v.Number != n || v.State != items.StateLanding {
		t.Fatalf("land: %d %s, want 202 with the item landing", r.Status, r.Body)
	}
	eventually(t, 30*time.Second, "the landing", func() bool { return slices.Equal(landRequests(f.p), []int{5}) })
	eventually(t, 30*time.Second, "the item is done", func() bool { return f.item(t, n).State == items.StateDone })

	// The Admin X, who is not the owner, may ask too.
	m := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 7, p: f.p})
	if r := f.landNow(t, f.admin, m); r.Status != http.StatusAccepted {
		t.Fatalf("land as X: %d %s", r.Status, r.Body)
	}
	eventually(t, 30*time.Second, "X's landing", func() bool { return slices.Equal(landRequests(f.p), []int{5, 7}) })
	eventually(t, 30*time.Second, "X's item is done", func() bool { return f.item(t, m).State == items.StateDone })

	// The order, an approval and an origin decision.
	f.exec(t, `UPDATE outpost_items SET hold = '' WHERE number = ?`, other)
	later := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 8, p: f.p, landingAt: "2026-12-02T00:00:00.000Z"})
	wantError(t, f.landNow(t, f.a, later), http.StatusConflict, fmt.Sprintf("item %d lands first", other))
	f.openApproval(t, other, f.b.ID)
	wantError(t, f.landNow(t, f.a, other), http.StatusConflict, "waiting for approval by b")
	cancelAsks()
	ctx := clock.With(context.Background(), f.clock.Now)
	if err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error {
		return items.AskAdmins(ctx, tx, "origin", items.Ref(other), "Origin", "origin stops it", nil)
	}); err != nil {
		t.Fatal(err)
	}
	wantError(t, f.landNow(t, f.a, other), http.StatusConflict, "waiting for the origin decision")

	// A landed item, and one whose landing is under way, cannot be
	// abandoned.
	abandon := func() *servertest.Response {
		return f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(other, 10)+"/abandon", f.a.Key, nil)
	}
	f.exec(t, `UPDATE outpost_items SET state = 'verifying' WHERE number = ?`, other)
	wantError(t, abandon(), http.StatusConflict, "item is verifying")
	f.exec(t, `UPDATE outpost_items SET state = 'publishing' WHERE number = ?`, other)
	wantError(t, abandon(), http.StatusConflict, "item is publishing")
	f.exec(t, `UPDATE outpost_items SET state = 'landing' WHERE number = ?`, other)
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = ? WHERE id = ?`, other, f.pID)
	wantError(t, abandon(), http.StatusConflict, fmt.Sprintf("item %d's landing is under way", other))
	if it := f.item(t, other); it.State != items.StateLanding {
		t.Fatalf("item %d is %s after the refused abandons, want landing", other, it.State)
	}
}
