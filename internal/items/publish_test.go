package items_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// addSession stores an ended session of item n that spent the tokens.
func (f *fixture) addSession(t *testing.T, n int64, input, output int) {
	t.Helper()
	f.exec(t, `INSERT INTO outpost_item_sessions (id, item_number, step, state, started_at, ended_at, input_tokens, output_tokens)
		VALUES (?, ?, 'implementer', 'ended', '2026-12-01T00:00:00.000Z', '2026-12-01T00:01:00.000Z', ?, ?)`,
		fmt.Sprintf("s-%d-%d", n, input), n, input, output)
}

// doneEntry is an entry of the inbox section done.
type doneEntry struct {
	ID         string `json:"id"`
	ItemNumber int64  `json:"item_number"`
	Change     *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"change"`
	Commit    string `json:"commit"`
	Tokens    int64  `json:"tokens"`
	CreatedAt string `json:"created_at"`
}

// doneOf is the section done of the member's inbox.
func (f *fixture) doneOf(t *testing.T, m member) []doneEntry {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/me/inbox", m.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("inbox: %d %s", r.Status, r.Body)
	}
	var v struct {
		Done []doneEntry `json:"done"`
	}
	r.JSON(t, &v)
	return v.Done
}

// notified are the member's notifications of the type, as title|body|link.
func (f *fixture) notified(t *testing.T, userID, typ string) []string {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT e.title, e.body, e.link FROM outpost_notifications n
		JOIN outpost_notify_events e ON e.id = n.event_id WHERE n.user_id = ? AND e.type = ? ORDER BY n.created_at`, userID, typ)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title, body, link string
		if err := rows.Scan(&title, &body, &link); err != nil {
			t.Fatal(err)
		}
		out = append(out, title+"|"+body+"|"+link)
	}
	return out
}

// noForce fails when a push request asked for a force.
func noForce(t *testing.T, p *fakeparley.Hub) {
	t.Helper()
	for _, r := range p.RequestsTo(fakeparley.RoutePush) {
		if strings.Contains(string(r.Body), "force") {
			t.Fatalf("a push asked for a force: %s", r.Body)
		}
	}
}

func TestPublish(t *testing.T) {
	t.Parallel()
	f := newLandFixture(t, noTick)
	n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
	f.landOnce()
	landed := f.item(t, n).LandedSHA
	f.addSession(t, n, 10000, 2000)
	f.addSession(t, n, 300, 45)
	f.landOnce()

	pushes := f.p.RequestsTo(fakeparley.RoutePush)
	if len(pushes) != 1 || !strings.HasSuffix(pushes[0].Path, "/workspaces/p/branches/main/push") {
		t.Fatalf("push requests %v, want one of main", pushes)
	}
	noForce(t, f.p)
	if it := f.item(t, n); it.State != items.StateDone {
		t.Fatalf("item %d is %s after its push, want done", n, it.State)
	}
	if w := f.workspaceRow(t, f.pID); w.LandingItem != 0 {
		t.Fatalf("the workspace's landing is held by item %d", w.LandingItem)
	}
	want := fmt.Sprintf("Item %d is done|change 5, commit %s, 12345 tokens|/items/%d", n, sha7(landed), n)
	if got := f.notified(t, f.a.ID, "item_done"); !slices.Equal(got, []string{want}) {
		t.Fatalf("A's item_done notifications %q, want %q", got, want)
	}
	done := f.doneOf(t, f.a)
	if len(done) != 1 || done[0].ID == "" || done[0].ItemNumber != n || done[0].Change == nil || done[0].Change.Number != 5 ||
		done[0].Change.URL == "" || done[0].Commit != landed || done[0].Tokens != 12345 || done[0].CreatedAt == "" {
		t.Fatalf("A's done section %+v, want item %d's entry with change 5, commit %s and 12345 tokens", done, n, landed)
	}
	if got := f.doneOf(t, f.b); len(got) != 0 {
		t.Fatalf("B's done section %+v, want none", got)
	}
	if r := f.Do(t, http.MethodDelete, "/api/v1/me/done/"+done[0].ID, f.b.Key, nil); r.Status != http.StatusNotFound {
		t.Fatalf("B removing A's entry: %d, want 404", r.Status)
	}
	if r := f.Do(t, http.MethodDelete, "/api/v1/me/done/"+done[0].ID, f.a.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("removing the entry: %d %s", r.Status, r.Body)
	}
	if got := f.doneOf(t, f.a); len(got) != 0 {
		t.Fatalf("A's done section after the removal: %+v", got)
	}

	// GitHub: nothing to push.
	g, gRepo, gID, _ := f.githubG(t, threeChecks, false)
	m := f.landingItem(t, landing{workspace: gID, repo: gRepo, change: 7})
	g.AddPull("acme/g", fakegithub.Pull{Number: 7, Head: items.Branch(m), Base: "main"})
	f.landOnce()
	f.landOnce()
	if it := f.item(t, m); it.State != items.StateDone {
		t.Fatalf("item %d is %s on github, want done", m, it.State)
	}
	for _, r := range g.Requests() {
		if strings.Contains(r.Path, "push") || strings.Contains(r.Path+"?"+r.Query, "receive-pack") {
			t.Fatalf("a push %s %s to github while publishing", r.Method, r.Path)
		}
	}
	if done := f.doneOf(t, f.a); len(done) != 1 || done[0].ItemNumber != m || done[0].Change.Number != 7 || done[0].Tokens != 0 {
		t.Fatalf("A's done section %+v, want item %d's entry with change 7", done, m)
	}
}

func TestPublish_Tokens(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	n := f.newItem(t, f.a, "w", "Greet").Number
	f.script(t, n, agenttest.UsageFile, []agenttest.Usage{
		{InputTokens: 10000, OutputTokens: 2000, CacheReadInputTokens: 999},
		{InputTokens: 300, OutputTokens: 45},
	})
	f.plan(t, f.a.Key, n)
	eventually(t, 30*time.Second, "the planner and the reviewer ended", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ? AND state = 'ended'
			AND step IN ('planner', 'reviewer')`, n) == 2
	})
	rows, err := f.DB().SqlDB.Query(`SELECT step, input_tokens, output_tokens FROM outpost_item_sessions WHERE item_number = ?
		ORDER BY started_at, step`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var step string
		var in, out int
		if err := rows.Scan(&step, &in, &out); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %d+%d", step, in, out))
	}
	if !slices.Equal(got, []string{"planner 10000+2000", "reviewer 300+45"}) {
		t.Fatalf("the sessions' tokens %v, want the planner's 10000+2000 and the reviewer's 300+45, no cache tokens", got)
	}
}

func TestPublish_Refused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// fail makes publishing fail; heal undoes it.
		fail, heal func(f *landFixture)
		// runs is how many passes publishing fails before origin is
		// raised; 0 for a failure that raises nothing.
		runs   int
		reason string
	}{
		{name: "a refused push", runs: 1, reason: "rejected",
			fail: func(f *landFixture) {
				f.p.SetError(fakeparley.RoutePush, http.StatusConflict, "rejected: main is protected")
			},
			heal: func(f *landFixture) { f.p.SetError(fakeparley.RoutePush, 0, "") }},
		{name: "a diverged origin", runs: 1, reason: "origin has diverged",
			fail: func(f *landFixture) {
				f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "diverged", LocalSHA: f.pRepo.Head("main"), OriginSHA: "0abc"})
			},
			heal: func(f *landFixture) { f.p.SetSync("p") }},
		{name: "three failed syncs", runs: 3, reason: "sync",
			fail: func(f *landFixture) {
				f.p.SetError(fakeparley.RouteSync, http.StatusInternalServerError, "the sync broke")
			},
			heal: func(f *landFixture) { f.p.SetError(fakeparley.RouteSync, 0, "") }},
		{name: "two failed syncs then a success", runs: 0,
			fail: func(f *landFixture) {
				f.p.SetError(fakeparley.RouteSync, http.StatusInternalServerError, "the sync broke")
			},
			heal: func(f *landFixture) { f.p.SetError(fakeparley.RouteSync, 0, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandFixture(t, noTick)
			n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
			f.landOnce()
			tc.fail(f)
			passes := tc.runs
			if passes == 0 {
				passes = 2
			}
			for i := 1; i <= passes; i++ {
				f.landOnce()
				if open := f.openAdminDecisions(t, n, "origin"); i < tc.runs && len(open) != 0 {
					t.Fatalf("origin raised after %d failed passes, want after %d", i, tc.runs)
				}
			}
			if it := f.item(t, n); it.State != items.StatePublishing {
				t.Fatalf("item %d is %s, want publishing", n, it.State)
			}
			if tc.runs == 0 {
				tc.heal(f)
				f.landOnce()
				if open := f.openAdminDecisions(t, n, "origin"); len(open) != 0 {
					t.Fatalf("origin raised %v after two failed syncs", open)
				}
				if it := f.item(t, n); it.State != items.StateDone {
					t.Fatalf("item %d is %s after a sync that worked, want done", n, it.State)
				}
				return
			}
			open := f.openAdminDecisions(t, n, "origin")
			if len(open) != 2 || !slices.Equal(open[f.admin.ID], []string{"retry"}) || !slices.Equal(open[f.y.ID], []string{"retry"}) {
				t.Fatalf("open origin decisions %v, want retry to X and Y", open)
			}
			var body string
			if err := f.DB().SqlDB.QueryRow(`SELECT body FROM outpost_asks WHERE kind = 'origin' AND state = 'open' AND to_id = ?`,
				f.admin.ID).Scan(&body); err != nil || !strings.Contains(body, tc.reason) {
				t.Fatalf("the origin decision's body %q, want it to hold %q", body, tc.reason)
			}
			// Nothing more happens until it is answered.
			before := len(f.p.Requests())
			f.landOnce()
			if len(f.p.Requests()) != before {
				t.Fatalf("publishing went on while origin was open: %v", f.p.Requests()[before:])
			}
			tc.heal(f)
			pushes := len(f.p.RequestsTo(fakeparley.RoutePush))
			if r := f.answerAs(t, f.admin, n, "origin", "retry"); r.Status != http.StatusOK {
				t.Fatalf("retry: %d %s", r.Status, r.Body)
			}
			f.landOnce()
			if got := len(f.p.RequestsTo(fakeparley.RoutePush)); got != pushes+1 {
				t.Fatalf("%d pushes after the retry, want one more than %d", got, pushes)
			}
			noForce(t, f.p)
			if it := f.item(t, n); it.State != items.StateDone {
				t.Fatalf("item %d is %s after the retry, want done", n, it.State)
			}
		})
	}

	// Publishing syncs before it pushes.
	t.Run("sync first", func(t *testing.T) {
		t.Parallel()
		f := newLandFixture(t, noTick)
		n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
		f.landOnce()
		start := len(f.p.Requests())
		f.landOnce()
		var seen []string
		for _, r := range f.p.Requests()[start:] {
			if r.Route == fakeparley.RouteSync || r.Route == fakeparley.RoutePush {
				seen = append(seen, r.Route)
			}
		}
		if !slices.Equal(seen, []string{fakeparley.RouteSync, fakeparley.RoutePush}) {
			t.Fatalf("publishing item %d sent %v, want the sync then the push", n, seen)
		}
	})

	// A diverged origin at landing time asks once and keeps the item
	// landing until the answer.
	t.Run("diverged at landing", func(t *testing.T) {
		t.Parallel()
		f := newLandFixture(t, noTick)
		n := f.landingItem(t, landing{workspace: f.pID, repo: f.pRepo, change: 5, p: f.p})
		f.p.SetSync("p", fakeparley.SyncBranch{Name: "main", Result: "diverged", LocalSHA: f.pRepo.Head("main"), OriginSHA: "0abc"})
		f.landOnce()
		f.landOnce()
		if open := f.openAdminDecisions(t, n, "origin"); len(open) != 2 {
			t.Fatalf("open origin decisions %v, want one to each of X and Y", open)
		}
		if c := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'origin'`); c != 2 {
			t.Fatalf("%d origin decisions, want 2: raised once", c)
		}
		if it := f.item(t, n); it.State != items.StateLanding || len(landRequests(f.p)) != 0 {
			t.Fatalf("item %d is %s with land requests %v, want landing with none", n, it.State, landRequests(f.p))
		}
		f.p.SetSync("p")
		if r := f.answerAs(t, f.y, n, "origin", "retry"); r.Status != http.StatusOK {
			t.Fatalf("retry: %d %s", r.Status, r.Body)
		}
		f.landOnce()
		if got := landRequests(f.p); !slices.Equal(got, []int{5}) {
			t.Fatalf("land requests %v after the retry, want change 5", got)
		}
	})
}
