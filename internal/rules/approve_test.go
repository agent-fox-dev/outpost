package rules_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// getRule reads rule id as m.
func (f *fixture) getRule(t *testing.T, m member, id int64) ruleView {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, path("rules", id), m.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /rules/%d: %d %s", id, r.Status, r.Body)
	}
	var v ruleView
	r.JSON(t, &v)
	return v
}

// decideRule answers rule id's open decision as m with the option and
// the comment, wanting 200.
func (f *fixture) decideRule(t *testing.T, m member, id int64, option, comment string) {
	t.Helper()
	did, _, _ := f.openRule(t, id)
	f.decide(t, m, did, map[string]any{"option": option, "comment": comment})
}

// notified answers the titles, bodies and links of the notifications of
// the type to m.
func (f *fixture) notified(t *testing.T, m member, typ string) [][3]string {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT e.title, e.body, e.link FROM outpost_notifications n
		JOIN outpost_notify_events e ON e.id = n.event_id WHERE n.user_id = ? AND e.type = ? ORDER BY n.created_at`, m.ID, typ)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var n [3]string
		if err := rows.Scan(&n[0], &n[1], &n[2]); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// recordTask answers a new decision of task n with the record and answers
// the rule.
func (f *fixture) recordTask(t *testing.T, n int64, title, form string) *ruleView {
	t.Helper()
	id := f.taskDecision(t, n, title, "Context of "+title)
	rule := f.decide(t, f.a, id, map[string]any{"option": "approve", "comment": "because", "record": map[string]any{"form": form}}).rule(t)
	if rule == nil {
		t.Fatalf("no rule for %q", title)
	}
	return rule
}

// landRequests answers the expected versions of the land requests to p.
func (f *fixture) landRequests(t *testing.T) []int {
	t.Helper()
	var out []int
	for _, r := range f.p.RequestsTo(fakeparley.RouteLand) {
		var body struct {
			ExpectedVersion int `json:"expected_version"`
		}
		_ = json.Unmarshal(r.Body, &body)
		out = append(out, body.ExpectedVersion)
	}
	return out
}

func TestRule_Approve(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// On Parley: the three checks passed on the change's version, the
	// land at that version, then the default branch pushed to origin.
	rule := f.decide(t, f.a, f.d, map[string]any{"option": "approve", "comment": "fine", "record": map[string]any{"form": "decision"}}).rule(t)
	f.decideRule(t, f.a, rule.ID, "approve", "")
	got := f.getRule(t, f.a, rule.ID)
	if got.State != "landed" || got.Commit == "" {
		t.Fatalf("the rule is %+v, want landed with its commit", got)
	}
	reports := f.p.CheckReports("p")
	if len(reports) != 3 {
		t.Fatalf("%d checks reported, want 3: %+v", len(reports), reports)
	}
	for _, c := range reports {
		if c.Change != rule.Change.Number || c.Version != 1 || c.Status != "passed" || c.Summary != "rule approved by a" {
			t.Fatalf("a check reported %+v", c)
		}
	}
	if lands := f.landRequests(t); len(lands) != 1 || lands[0] != 1 {
		t.Fatalf("the lands asked versions %v, want [1]", lands)
	}
	if pushes := f.p.RequestsTo(fakeparley.RoutePush); len(pushes) != 1 || !strings.Contains(pushes[0].Path, "/branches/main/push") {
		t.Fatalf("the pushes of the default branch are %+v", pushes)
	}
	if text := show(t, f.pRepo, "main", rule.Path); text != got.Text {
		t.Fatalf("main holds %q, want the rule's text", text)
	}
	if f.count(t, `SELECT COUNT(*) FROM outpost_workspaces WHERE name = 'p' AND landing_item IS NULL`) != 1 {
		t.Fatal("the rule took the workspace's landing")
	}

	// After a revise, the revised head lands at its version.
	rule = f.recordTask(t, f.task1, "Use tabs", "adr")
	f.decideRule(t, f.a, rule.ID, "revise", "Tabs, always.")
	f.decideRule(t, f.a, rule.ID, "approve", "")
	got = f.getRule(t, f.a, rule.ID)
	if got.State != "landed" {
		t.Fatalf("the revised rule is %+v", got)
	}
	if lands := f.landRequests(t); len(lands) != 2 || lands[1] != 2 {
		t.Fatalf("the lands asked versions %v, want the revised version 2 last", lands)
	}
	if text := show(t, f.pRepo, "main", rule.Path); !strings.Contains(text, "Tabs, always.") {
		t.Fatalf("main holds %q, want the revised text", text)
	}

	// On GitHub: three statuses and the merge.
	rule = f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	f.decideRule(t, f.a, rule.ID, "approve", "")
	if got := f.getRule(t, f.a, rule.ID); got.State != "landed" {
		t.Fatalf("the GitHub rule is %+v", got)
	}
	if n := len(f.g.RequestsTo(fakegithub.RouteCreateStatus)); n != 3 {
		t.Fatalf("%d statuses, want 3", n)
	}
	if n := len(f.g.RequestsTo(fakegithub.RouteMergePull)); n != 1 {
		t.Fatalf("%d merges, want 1", n)
	}
	show(t, f.gRepo, "main", rule.Path)

	// A Driver does not answer the author's rule decision.
	rule = f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	did, _, _ := f.openRule(t, rule.ID)
	r := f.s.Do(t, http.MethodPost, path("decisions", did, "answer"), f.b.Key, map[string]any{"option": "approve"})
	wantError(t, r, http.StatusForbidden, "only a can answer this rule decision")

	// On Git, revised, with main moved since the branch was cut: merged
	// with a merge commit and pushed.
	f.decideRule(t, f.a, rule.ID, "revise", "Tabs it is.")
	moved := f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{"README.md": "moved\n"}, "move main")
	f.decideRule(t, f.a, rule.ID, "approve", "")
	got = f.getRule(t, f.a, rule.ID)
	if got.State != "landed" {
		t.Fatalf("the Git rule is %+v", got)
	}
	if head := f.q.Head(gitrepo.DefaultBranch); head != got.Commit {
		t.Fatalf("main is at %s, want the rule's commit %s", head, got.Commit)
	}
	if parents := git(t, f.q, "log", "-1", "--format=%P", "main"); !strings.HasPrefix(parents, moved+" ") {
		t.Fatalf("the merge's parents are %q, want main's %s first", parents, moved)
	}
	if text := show(t, f.q, "main", rule.Path); !strings.Contains(text, "Tabs it is.") {
		t.Fatalf("main holds %q, want the revised text", text)
	}
}

func TestRule_ReviseDiscard(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	date := f.today()
	title := fmt.Sprintf("Plan for item %d: %s", f.item1, packageTitle)

	rule := f.decide(t, f.a, f.d, map[string]any{"option": "approve", "comment": "fine", "record": map[string]any{"form": "decision"}}).rule(t)
	fork := f.p.Repo("p--r1")
	first := git(t, fork, "rev-parse", "rule-1")

	// revise without a comment is refused before anything is stored.
	did, _, _ := f.openRule(t, rule.ID)
	r := f.s.Do(t, http.MethodPost, path("decisions", did, "answer"), f.a.Key, map[string]any{"option": "revise"})
	wantError(t, r, http.StatusBadRequest, "revise needs the new text as its comment")
	if f.state(t, did) != "open" {
		t.Fatal("the refused revise was stored")
	}

	f.decideRule(t, f.a, rule.ID, "revise", "Plans stay under 6 tasks.")
	want := "# " + title + "\n\nPlans stay under 6 tasks.\n\n---\nRecorded by a on " + date + "\n"
	if parent := git(t, fork, "rev-parse", "rule-1^"); parent != first {
		t.Fatalf("the revision's parent is %s, want the first commit %s", parent, first)
	}
	if got := show(t, fork, "rule-1", rule.Path); got != want {
		t.Fatalf("the revised file is %q, want %q", got, want)
	}
	if f.ruleDecisions(t, f.a) != 1 {
		t.Fatalf("%d open rule decisions, want the new one", f.ruleDecisions(t, f.a))
	}
	if got := f.getRule(t, f.a, rule.ID); got.Text != want || got.State != "proposed" {
		t.Fatalf("the rule is %+v", got)
	}

	// discard abandons the change on Parley.
	f.decideRule(t, f.a, rule.ID, "discard", "")
	if got := f.getRule(t, f.a, rule.ID); got.State != "discarded" {
		t.Fatalf("the rule is %s, want discarded", got.State)
	}
	if abandons := f.p.RequestsTo(fakeparley.RouteAbandon); len(abandons) != 1 ||
		abandons[0].Path != fmt.Sprintf("/api/v1/workspaces/p/changes/%d/abandon", rule.Change.Number) {
		t.Fatalf("the abandons are %+v", abandons)
	}

	// A steering rule's revise replaces only its line.
	steer := f.recordTask(t, f.task1, "Small plans", "steering")
	f.decideRule(t, f.a, steer.ID, "revise", "Plans are small.")
	if got := show(t, f.p.Repo(fmt.Sprintf("p--r%d", steer.ID)), steer.Branch, ".specs/steering.md"); got != "- Plans are small. (a, "+date+")\n" {
		t.Fatalf("the revised steering is %q", got)
	}
	f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{".specs/steering.md": "# Steering\n- x\n- y\n"}, "steering")
	qs := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "steering"}}).rule(t)
	f.decideRule(t, f.a, qs.ID, "revise", "Use tabs.")
	if got := show(t, f.q, qs.Branch, ".specs/steering.md"); got != "# Steering\n- x\n- y\n- Use tabs. (a, "+date+")\n" {
		t.Fatalf("the revised steering is %q", got)
	}

	// An ADR's revise keeps its heading and status.
	adr := f.recordTask(t, f.task1, "Use tabs", "adr")
	f.decideRule(t, f.a, adr.ID, "revise", "Tabs, always.")
	wantADR := "# 0004. Use tabs\n\nStatus: accepted\n\nTabs, always.\n\n---\nRecorded by a on " + date + "\n"
	if got := show(t, f.p.Repo(fmt.Sprintf("p--r%d", adr.ID)), adr.Branch, adr.Path); got != wantADR {
		t.Fatalf("the revised ADR is %q, want %q", got, wantADR)
	}

	// discard closes the pull request on GitHub and does nothing on Git.
	gr := f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	f.decideRule(t, f.a, gr.ID, "discard", "")
	closes := f.g.RequestsTo(fakegithub.RouteUpdatePull)
	if len(closes) != 1 || !strings.Contains(string(closes[0].Body), `"closed"`) ||
		closes[0].Path != fmt.Sprintf("/repos/acme/g/pulls/%d", gr.Change.Number) {
		t.Fatalf("the pull request updates are %+v", closes)
	}
	f.decideRule(t, f.a, qs.ID, "discard", "")
	if got := f.getRule(t, f.a, qs.ID); got.State != "discarded" {
		t.Fatalf("the Git rule is %s", got.State)
	}
}

func TestRule_LandFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// wantApproved checks the rule approved with the reason starting so.
	wantApproved := func(t *testing.T, id int64, reason string) ruleView {
		t.Helper()
		got := f.getRule(t, f.a, id)
		if got.State != "approved" || !strings.HasPrefix(got.Reason, reason) {
			t.Fatalf("the rule is %s with %q, want approved with %q", got.State, got.Reason, reason)
		}
		return got
	}

	// A conflict on Parley; the land route retries.
	f.p.QueueLand("p", fakeparley.LandAnswer{Kind: fakeparley.LandConflict, Message: "main moved"})
	rule := f.recordTask(t, f.task1, "Conflicting", "decision")
	f.decideRule(t, f.a, rule.ID, "approve", "")
	got := wantApproved(t, rule.ID, "land failed: landing conflicts with the default branch: ")
	if !strings.Contains(got.Reason, "main moved") {
		t.Fatalf("the reason %q lacks the hub's message", got.Reason)
	}
	n := f.notified(t, f.a, "rule_failed")
	if len(n) != 1 || n[0] != [3]string{fmt.Sprintf("Rule %d did not land", rule.ID), got.Reason, fmt.Sprintf("/rules/%d", rule.ID)} {
		t.Fatalf("the notifications are %q", n)
	}
	r := f.s.Do(t, http.MethodPost, path("rules", rule.ID, "land"), f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("POST land: %d %s", r.Status, r.Body)
	}
	if got := f.getRule(t, f.a, rule.ID); got.State != "landed" || got.Reason != "" {
		t.Fatalf("the retried rule is %+v", got)
	}
	wantError(t, f.s.Do(t, http.MethodPost, path("rules", rule.ID, "land"), f.a.Key, nil), http.StatusConflict, "rule is landed")

	// A workspace whose item is landing.
	rule = f.recordTask(t, f.task1, "Waiting", "decision")
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = 9 WHERE name = 'p'`)
	f.decideRule(t, f.a, rule.ID, "approve", "")
	wantApproved(t, rule.ID, "item 9 is landing")
	f.exec(t, `UPDATE outpost_workspaces SET landing_item = NULL WHERE name = 'p'`)

	// A change with no version for its head.
	rule = f.recordTask(t, f.task1, "Versionless", "decision")
	f.exec(t, `UPDATE outpost_rules SET hub_version = NULL WHERE id = ?`, rule.ID)
	f.p.SetError(fakeparley.RouteChangeByCommit, http.StatusNotFound, "no change")
	f.decideRule(t, f.a, rule.ID, "approve", "")
	head := f.text(t, `SELECT head_sha FROM outpost_rules WHERE id = ?`, rule.ID)
	wantApproved(t, rule.ID, fmt.Sprintf("change %d has no version for %s", rule.Change.Number, head[:7]))
	f.p.SetError(fakeparley.RouteChangeByCommit, 0, "")

	// The push of the default branch fails after the landing: landed,
	// and the land route retries only the push.
	rule = f.recordTask(t, f.task1, "Unpushed", "decision")
	f.p.SetError(fakeparley.RoutePush, http.StatusBadGateway, "origin is down")
	f.decideRule(t, f.a, rule.ID, "approve", "")
	got = f.getRule(t, f.a, rule.ID)
	if got.State != "landed" || !strings.HasPrefix(got.Reason, "landed; push to origin failed: ") {
		t.Fatalf("the rule is %+v", got)
	}
	lands := len(f.landRequests(t))
	f.p.SetError(fakeparley.RoutePush, 0, "")
	if r := f.s.Do(t, http.MethodPost, path("rules", rule.ID, "land"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("POST land: %d %s", r.Status, r.Body)
	}
	if got := f.getRule(t, f.a, rule.ID); got.State != "landed" || got.Reason != "" || len(f.landRequests(t)) != lands {
		t.Fatalf("the retried push left %+v, %d lands", got, len(f.landRequests(t))-lands)
	}

	// On GitHub a merge refused.
	f.g.SetError(fakegithub.RouteMergePull, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
	rule = f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	f.decideRule(t, f.a, rule.ID, "approve", "")
	if got := wantApproved(t, rule.ID, "land failed: "); !strings.Contains(got.Reason, "Pull Request is not mergeable") {
		t.Fatalf("the reason %q lacks GitHub's message", got.Reason)
	}

	// On Git a push refused, then a merge that conflicts.
	rule = f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	gitrepo.RefusePushes(f.q.Dir, true)
	f.decideRule(t, f.a, rule.ID, "approve", "")
	gitrepo.RefusePushes(f.q.Dir, false)
	if got := wantApproved(t, rule.ID, "push failed: "); !strings.Contains(got.Reason, "pushes to this repository are refused") {
		t.Fatalf("the reason %q lacks git's message", got.Reason)
	}
	id := f.request(t, f.task3, "Conflict?")
	rule = f.answer(t, f.a, id, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{rule.Path: "other\n"}, "the same file")
	f.decideRule(t, f.a, rule.ID, "approve", "")
	wantApproved(t, rule.ID, "land failed: merge conflict")
}

func TestRule_LandsOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rule := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	f.exec(t, `UPDATE outpost_rules SET state = 'approved' WHERE id = ?`, rule.ID)
	statuses := make(chan int, 2)
	for range 2 {
		go func() {
			statuses <- f.s.Do(t, http.MethodPost, path("rules", rule.ID, "land"), f.a.Key, nil).Status
		}()
	}
	got := []int{<-statuses, <-statuses}
	slices.Sort(got)
	if got[0] != http.StatusOK || got[1] != http.StatusConflict {
		t.Fatalf("two lands at once answered %v, want one 200 and one 409", got)
	}
	if landed := f.getRule(t, f.a, rule.ID); landed.State != "landed" || landed.Reason != "" ||
		git(t, f.q, "rev-list", "--count", landed.Commit+"..main") != "0" {
		t.Fatalf("the rule is %+v after two lands at once", landed)
	}
}

func TestRule_ReviseAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rule := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	f.decideRule(t, f.a, rule.ID, "revise", "Tabs, always.")
	// The same text again changes nothing and asks again.
	f.decideRule(t, f.a, rule.ID, "revise", "Tabs, always.")
	if n := f.ruleDecisions(t, f.a); n != 1 {
		t.Fatalf("%d open rule decisions after the same revise twice, want 1", n)
	}
	// A revise that fails asks again, with the notice.
	f.exec(t, `UPDATE outpost_rules SET branch = 'rule-gone' WHERE id = ?`, rule.ID)
	f.decideRule(t, f.a, rule.ID, "revise", "Spaces, after all.")
	if n := f.ruleDecisions(t, f.a); n != 1 {
		t.Fatalf("%d open rule decisions after a failed revise, want 1", n)
	}
	if notices := f.taskNotices(t, f.task3); !slices.ContainsFunc(notices, func(n string) bool {
		return strings.HasPrefix(n, fmt.Sprintf("rule %d not revised: ", rule.ID))
	}) {
		t.Fatalf("the task's notices %q hold no failed revise", notices)
	}
}

func TestRule_DiscardKeepsGoing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rule := f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "adr"}}).rule(t)
	f.g.SetError(fakegithub.RouteUpdatePull, http.StatusInternalServerError, "pulls are failing")
	f.decideRule(t, f.a, rule.ID, "discard", "")
	if got := f.getRule(t, f.a, rule.ID); got.State != "discarded" {
		t.Fatalf("the rule is %s after a discard whose change stayed open, want discarded", got.State)
	}
	if notices := f.taskNotices(t, f.task4); !slices.ContainsFunc(notices, func(n string) bool {
		return strings.HasPrefix(n, fmt.Sprintf("rule %d discarded; change %d not closed: ", rule.ID, rule.Change.Number))
	}) {
		t.Fatalf("the task's notices %q do not say the change stayed open", notices)
	}
}

func TestRule_ReviseSteeringOwnLine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	line := "- Use tabs?: yes (a, " + f.today() + ")\n"
	f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{".specs/steering.md": "# Steering\n\n" + line}, "an earlier rule")
	rule := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "steering"}}).rule(t)
	f.decideRule(t, f.a, rule.ID, "revise", "Tabs only.")
	want := "# Steering\n\n" + line + "- Tabs only. (a, " + f.today() + ")\n"
	if got := show(t, f.q, "rule-"+strconv.FormatInt(rule.ID, 10), ".specs/steering.md"); got != want {
		t.Fatalf("the revised steering file is %q, want %q", got, want)
	}
}
