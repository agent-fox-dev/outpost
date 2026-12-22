package rules_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// landedSHA is the commit the fixture's items landed at.
const landedSHA = "abcdef1234567890abcdef1234567890abcdef12"

// ctx is a context of the server's clock and its runner, as the item
// loop's.
func (f *fixture) ctx() context.Context {
	return tasks.WithRunner(clock.With(context.Background(), f.clock.Now), f.s.Tasks())
}

// issued creates m's item on ws imported from the issue of the number,
// with the change 40+number open and landed at landedSHA, in the state,
// and answers its number. The issue is added to the workspace's fake hub.
func (f *fixture) issued(t *testing.T, ws string, issue int64, state string) int64 {
	t.Helper()
	f.exec(t, `UPDATE outpost_workspaces SET spec_root = 1, items_allowed = 1, items_reason = '' WHERE name = ?`, ws)
	n := f.createItem(t, f.a, ws, fmt.Sprintf("From issue %d", issue))
	if issue != 0 {
		switch ws {
		case "p":
			f.p.AddIssue("p", fakeparley.Issue{Number: issue, Title: "Issue"})
		case "g":
			f.g.AddIssue("acme/g", fakegithub.Issue{Number: issue, Title: "Issue"})
		}
		f.exec(t, `UPDATE outpost_items SET issue = ? WHERE number = ?`,
			fmt.Sprintf(`{"number":%d,"url":"https://forge.example/issues/%d"}`, issue, issue), n)
	}
	f.exec(t, `UPDATE outpost_items SET state = ?, hold = '', change = ?, landed_sha = ? WHERE number = ?`,
		state, fmt.Sprintf(`{"number":%d,"url":"https://forge.example/changes/%d"}`, 40+issue, 40+issue), landedSHA, n)
	return n
}

// move moves item n by the event, as the item engine does, and waits
// until the move's issue updates, if any, are queued.
func (f *fixture) move(t *testing.T, n int64, event string) {
	t.Helper()
	f.tx(t, func(tx *sql.Tx) error { return items.Move(f.ctx(), tx, n, event) })
	f.settle(t)
}

// settle gives the goroutines that queue issue updates time to write.
func (f *fixture) settle(t *testing.T) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
}

// runIssues sends the issue updates due at the clock's time.
func (f *fixture) runIssues(t *testing.T) {
	t.Helper()
	f.s.Rules().RunIssueUpdates(f.ctx())
}

// sent is a request a fake hub received about an issue: its route, the
// issue's number and the body.
type sent struct {
	Route string
	Issue int64
	Body  string
}

// issueRequests answers the requests the fakes received about issues, in
// order, for the workspace p or g.
func (f *fixture) issueRequests(ws string) []sent {
	var out []sent
	add := func(route, p string, body []byte) {
		parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(p, "/comments"), "/close"), "/")
		n, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		var v map[string]string
		_ = json.Unmarshal(body, &v)
		text := v["body"] + v["comment"]
		if v["state"] != "" {
			text = "state=" + v["state"]
		}
		out = append(out, sent{Route: route, Issue: n, Body: text})
	}
	switch ws {
	case "p":
		for _, r := range f.p.Requests() {
			if r.Route == fakeparley.RouteCommentIssue || r.Route == fakeparley.RouteCloseIssue {
				add(map[string]string{fakeparley.RouteCommentIssue: "comment", fakeparley.RouteCloseIssue: "close"}[r.Route], r.Path, r.Body)
			}
		}
	case "g":
		for _, r := range f.g.Requests() {
			if r.Route == fakegithub.RouteCommentIssue || r.Route == fakegithub.RouteUpdateIssue {
				add(map[string]string{fakegithub.RouteCommentIssue: "comment", fakegithub.RouteUpdateIssue: "update"}[r.Route], r.Path, r.Body)
			}
		}
	}
	return out
}

// of answers the requests about the issue.
func of(all []sent, issue int64) []sent {
	var out []sent
	for _, s := range all {
		if s.Issue == issue {
			out = append(out, s)
		}
	}
	return out
}

// wantSent fails the test unless the requests are exactly want.
func wantSent(t *testing.T, what string, got []sent, want ...sent) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: the hub received %+v, want %+v", what, got, want)
	}
}

func TestIssues_Follow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.p.AddIssue("p", fakeparley.Issue{Number: 7, Title: "Seven"})
	f.exec(t, `UPDATE outpost_items SET issue = '{"number":7,"url":"https://forge.example/issues/7"}',
		change = '{"number":47,"url":"https://forge.example/changes/47"}', landed_sha = ? WHERE number = ?`, landedSHA, f.item1)
	sha7 := landedSHA[:7]

	// The plan approved: the activation moves the item to ready.
	f.decide(t, f.a, f.d, map[string]any{"option": "approve"})
	f.move(t, f.item1, items.EventApproved)
	f.runIssues(t)
	wantSent(t, "approved", of(f.issueRequests("p"), 7), sent{"comment", 7, fmt.Sprintf("Outpost item %d plans this: change 47", f.item1)})

	// Done at the landed commit: one close carrying the comment.
	f.exec(t, `UPDATE outpost_items SET state = 'publishing' WHERE number = ?`, f.item1)
	f.move(t, f.item1, items.EventPublished)
	f.runIssues(t)
	wantSent(t, "done", of(f.issueRequests("p"), 7)[1:], sent{"close", 7, "Done in change 47, commit " + sha7})

	// Reverted, then reworked: one comment only.
	reverted := f.issued(t, "p", 8, items.StateVerifying)
	f.move(t, reverted, items.EventReverted)
	f.move(t, reverted, items.EventRework)
	f.runIssues(t)
	wantSent(t, "reverted", of(f.issueRequests("p"), 8), sent{"comment", 8, "Reverted: the health check failed on " + sha7})

	// Abandoned by a: through the route and by answers to a
	// session_failed, a plan and a blocked decision.
	routed := f.issued(t, "p", 9, items.StateImplementing)
	if r := f.s.Do(t, http.MethodPost, path("items", routed, "abandon"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandoning item %d: %d %s", routed, r.Status, r.Body)
	}
	for _, c := range []struct {
		issue       int64
		state, kind string
	}{{10, items.StateImplementing, "session_failed"}, {11, items.StatePlanning, "plan"}, {12, items.StateReviewing, "blocked"}} {
		n := f.issued(t, "p", c.issue, c.state)
		id := f.decision(t, decisions.New{Kind: c.kind, ItemRef: strconv.FormatInt(n, 10), Title: "Decide " + c.kind, To: f.a.ID})
		f.decide(t, f.a, id, map[string]any{"option": "abandon"})
	}
	f.settle(t)
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE abandoned_by = ?`, f.a.ID); got != 4 {
		t.Fatalf("%d items abandoned by a, want 4", got)
	}
	f.runIssues(t)
	for _, issue := range []int64{9, 10, 11, 12} {
		wantSent(t, fmt.Sprintf("abandoned, issue %d", issue), of(f.issueRequests("p"), issue), sent{"comment", issue, "Abandoned by a"})
	}

	// An item without an issue sends nothing; a plan approved twice is
	// told once.
	before := len(f.issueRequests("p"))
	plain := f.issued(t, "p", 0, items.StatePlanning)
	f.move(t, plain, items.EventApproved)
	f.move(t, plain, items.EventAbandon)
	twice := f.issued(t, "p", 13, items.StatePlanning)
	f.move(t, twice, items.EventApproved)
	f.exec(t, `UPDATE outpost_items SET state = 'planning' WHERE number = ?`, twice)
	f.move(t, twice, items.EventApproved)
	f.runIssues(t)
	f.runIssues(t)
	if got := f.issueRequests("p")[before:]; len(got) != 1 || got[0] != (sent{"comment", 13, fmt.Sprintf("Outpost item %d plans this: change 53", twice)}) {
		t.Fatalf("the plain item and the plan approved twice sent %+v", got)
	}

	// On GitHub: a comment, and for done a comment then the close.
	gItem := f.issued(t, "g", 7, items.StatePlanning)
	f.move(t, gItem, items.EventApproved)
	f.exec(t, `UPDATE outpost_items SET state = 'publishing' WHERE number = ?`, gItem)
	f.move(t, gItem, items.EventPublished)
	f.runIssues(t)
	gAbandoned := f.issued(t, "g", 8, items.StateImplementing)
	if r := f.s.Do(t, http.MethodPost, path("items", gAbandoned, "abandon"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandoning item %d: %d %s", gAbandoned, r.Status, r.Body)
	}
	f.settle(t)
	f.runIssues(t)
	wantSent(t, "on g", f.issueRequests("g"),
		sent{"comment", 7, fmt.Sprintf("Outpost item %d plans this: change 47", gItem)},
		sent{"comment", 7, "Done in change 47, commit " + sha7},
		sent{"update", 7, "state=closed"},
		sent{"comment", 8, "Abandoned by a"})
}

func TestIssues_Retry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	start := f.clock.Now()
	at := func(minutes int) {
		f.clock.Set(start.Add(time.Duration(minutes) * time.Minute))
		f.runIssues(t)
	}
	attempts := func(ws string, issue int64) int { return len(of(f.issueRequests(ws), issue)) }
	notices := func(n int64) []string {
		var out []string
		for _, text := range f.itemNotices(t, n) {
			if strings.HasPrefix(text, "issue ") {
				out = append(out, text)
			}
		}
		return out
	}

	// Parley fails every comment and close: tried at 0, 2, 5 and 10
	// minutes, then the notice.
	f.p.FailIssues(true)
	failing := f.issued(t, "p", 7, items.StatePublishing)
	f.move(t, failing, items.EventPublished)
	if got := f.text(t, `SELECT state FROM outpost_items WHERE number = ?`, failing); got != items.StateDone {
		t.Fatalf("item %d is %s, want done at once", failing, got)
	}
	for _, c := range []struct{ minute, attempts int }{{0, 1}, {1, 1}, {2, 2}, {3, 2}, {4, 2}, {5, 3}, {7, 3}, {9, 3}} {
		at(c.minute)
		if got := attempts("p", 7); got != c.attempts {
			t.Fatalf("after the run at %d minutes, %d attempts, want %d", c.minute, got, c.attempts)
		}
		if n := notices(failing); len(n) != 0 {
			t.Fatalf("a notice before the last attempt: %q", n)
		}
	}
	at(10)
	if n := notices(failing); attempts("p", 7) != 4 || len(n) != 1 || !strings.HasPrefix(n[0], "issue 7 not updated: ") {
		t.Fatalf("after 10 minutes: %d attempts, notices %q", attempts("p", 7), n)
	}
	at(30)
	if got := attempts("p", 7); got != 4 {
		t.Fatalf("%d attempts, want no 5th", got)
	}

	// A success on the second retry leaves no notice.
	start = f.clock.Now()
	recovers := f.issued(t, "p", 8, items.StatePublishing)
	f.move(t, recovers, items.EventPublished)
	at(0)
	at(2)
	f.p.FailIssues(false)
	at(5)
	at(10)
	if got, n := attempts("p", 8), notices(recovers); got != 3 || len(n) != 0 {
		t.Fatalf("recovering: %d attempts, notices %q, want 3 and none", got, n)
	}

	// GitHub fails the close alone: one comment, the close retried by
	// itself, then the notice.
	f.g.FailIssueClose(true)
	start = f.clock.Now()
	gItem := f.issued(t, "g", 7, items.StatePublishing)
	f.move(t, gItem, items.EventPublished)
	for _, m := range []int{0, 1, 2, 5, 10, 30} {
		at(m)
	}
	var comments, closes int
	for _, s := range of(f.issueRequests("g"), 7) {
		switch s.Route {
		case "comment":
			comments++
		case "update":
			closes++
		}
	}
	if n := notices(gItem); comments != 1 || closes != 4 || len(n) != 1 || !strings.HasPrefix(n[0], "issue 7 not updated: ") {
		t.Fatalf("on g: %d comments, %d closes, notices %q; want 1, 4 and one notice", comments, closes, n)
	}
}

func TestIssues_RolledBackMove(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.issued(t, "p", 7, items.StateImplementing)
	tx, err := f.s.DB().SqlDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := items.Abandon(f.ctx(), tx, n, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	f.runIssues(t)
	if got := f.issueRequests("p"); len(got) != 0 {
		t.Fatalf("a rolled-back abandon told the issue %+v", got)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_item_moves WHERE item_number = ?`, n); got != 0 {
		t.Fatalf("a rolled-back abandon left %d moves", got)
	}
}
