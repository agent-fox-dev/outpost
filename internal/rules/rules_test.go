package rules_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// fenced is a rule decision's body: the path, a blank line and the text
// in a fenced block.
func fenced(path, text string) string { return path + "\n\n```\n" + text + "```" }

// commitOf answers the author and the message of the commit at ref.
func commitOf(t *testing.T, repo *gitrepo.Repo, ref string) (string, string) {
	t.Helper()
	return git(t, repo, "log", "-1", "--format=%an <%ae>", ref), git(t, repo, "log", "-1", "--format=%s", ref)
}

func TestRecord_Writes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	date := f.today()
	title := fmt.Sprintf("Plan for item %d: %s", f.item1, packageTitle)
	slug := fmt.Sprintf("plan-for-item-%d-greet-the-world", f.item1)
	mainHead := f.pRepo.Head(gitrepo.DefaultBranch)

	// A plan decision answered revise with record decision.
	v := f.decide(t, f.a, f.d, map[string]any{"option": "revise", "comment": "keep plans small", "record": map[string]any{"form": "decision"}})
	rule := v.rule(t)
	wantPath := "docs/decisions/" + date + "-" + slug + ".md"
	if rule == nil || rule.ID != 1 || rule.Form != "decision" || rule.Path != wantPath || rule.Branch != "rule-1" || rule.Change == nil {
		t.Fatalf("the answer's rule is %+v, want rule 1 at %s on rule-1 with a change", rule, wantPath)
	}
	if v.State != "answered" {
		t.Fatalf("the decision is %s", v.State)
	}
	if ns := f.itemNotices(t, f.item1); !slices.Contains(ns, "a revision was asked by a") {
		t.Fatalf("the plan's revise did not run: %q", ns)
	}
	text := "# " + title + "\n\nAnswer: revise\n\nkeep plans small\n\n---\nRecorded by a on " + date + "\n"
	fork := f.p.Repo("p--r1")
	if fork == nil {
		t.Fatal("no fork p--r1")
	}
	if got := show(t, fork, "rule-1", wantPath); got != text {
		t.Fatalf("the rule's file is %q, want %q", got, text)
	}
	if parent := git(t, fork, "rev-parse", "rule-1^"); parent != mainHead {
		t.Fatalf("rule-1's parent is %s, want main's head %s", parent, mainHead)
	}
	if files := git(t, fork, "diff", "--name-only", "rule-1^", "rule-1"); files != wantPath {
		t.Fatalf("the commit changed %q", files)
	}
	author, subject := commitOf(t, fork, "rule-1")
	if author != "Outpost <outpost@outpost.invalid>" || subject != "docs: record decision "+slug {
		t.Fatalf("the commit is by %q with %q", author, subject)
	}
	var change *fakeparley.Change
	for _, c := range f.p.Changes("p") {
		if c.Number == rule.Change.Number {
			change = &c
		}
	}
	if change == nil || change.SourceWorkspace != "p--r1" || change.SourceBranch != "rule-1" || change.Title != "Rule: "+title {
		t.Fatalf("the change is %+v, want one from p--r1's rule-1 titled Rule: %s", change, title)
	}
	if change.Intent != text {
		t.Fatalf("the change's body is %q, want the text", change.Intent)
	}
	if change.State != "open" {
		t.Fatalf("the change is %s, want open (marked ready)", change.State)
	}
	did, dTitle, dBody := f.openRule(t, 1)
	if dTitle != "Record rule: "+title || dBody != fenced(wantPath, text) {
		t.Fatalf("the rule decision is %q %q", dTitle, dBody)
	}
	if to := f.text(t, `SELECT to_id FROM outpost_asks WHERE id = ?`, did); to != f.a.ID {
		t.Fatalf("the rule decision goes to %s, want a", to)
	}
	var got ruleView
	r := f.s.Do(t, http.MethodGet, path("rules", 1), f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /rules/1: %d %s", r.Status, r.Body)
	}
	r.JSON(t, &got)
	if got.State != "proposed" || got.Text != text || got.Path != wantPath {
		t.Fatalf("GET /rules/1 is %+v", got)
	}

	// Form adr numbers the ADR after the highest.
	adr := f.taskDecision(t, f.task1, "Use tabs", "Spaces or tabs.")
	v = f.decide(t, f.a, adr, map[string]any{"option": "approve", "comment": "tabs everywhere", "record": map[string]any{"form": "adr"}})
	rule = v.rule(t)
	if rule == nil || rule.Path != "docs/adr/0004-use-tabs.md" || rule.Branch != "rule-2" {
		t.Fatalf("the adr rule is %+v", rule)
	}
	adrText := "# 0004. Use tabs\n\nStatus: accepted\n\n## Context\n\nSpaces or tabs.\n\n## Decision\n\napprove: tabs everywhere\n\n---\nRecorded by a on " + date + "\n"
	if got := show(t, f.p.Repo("p--r2"), "rule-2", rule.Path); got != adrText {
		t.Fatalf("the ADR is %q, want %q", got, adrText)
	}
	if _, subject := commitOf(t, f.p.Repo("p--r2"), "rule-2"); subject != "docs: record adr use-tabs" {
		t.Fatalf("the commit message is %q", subject)
	}

	// Form steering creates .specs/steering.md where there is none.
	small := f.taskDecision(t, f.task1, "Small plans", "How big may a plan be?")
	v = f.decide(t, f.a, small, map[string]any{"option": "approve", "comment": "keep plans small", "record": map[string]any{"form": "steering"}})
	if rule = v.rule(t); rule == nil || rule.Path != ".specs/steering.md" {
		t.Fatalf("the steering rule is %+v", rule)
	}
	if got := show(t, f.p.Repo("p--r3"), "rule-3", ".specs/steering.md"); got != "- keep plans small (a, "+date+")\n" {
		t.Fatalf("the steering file is %q", got)
	}

	// A request answered by a Driver: the line appended to the steering
	// that exists, the rule decision to the Driver, on Git no change.
	f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{".specs/steering.md": "# Steering\n- x\n"}, "add steering")
	v = f.answer(t, f.b, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "steering"}})
	rule = v.rule(t)
	if rule == nil || rule.Form != "steering" || rule.Change != nil || rule.Branch != "rule-4" {
		t.Fatalf("the request's rule is %+v, want rule-4 with no change", rule)
	}
	want := "# Steering\n- x\n- Use tabs?: yes (b, " + date + ")\n"
	if got := show(t, f.q, "rule-4", ".specs/steering.md"); got != want {
		t.Fatalf("the steering file is %q, want %q", got, want)
	}
	if f.ruleDecisions(t, f.b) != 1 {
		t.Fatal("b holds no rule decision")
	}
	if _, title, body := f.openRule(t, 4); title != "Record rule: Use tabs?" || body != fenced(".specs/steering.md", "- Use tabs?: yes (b, "+date+")\n") {
		t.Fatalf("the request's rule decision is %q %q", title, body)
	}

	// On GitHub the branch is pushed to origin and a pull request opened
	// and marked ready.
	v = f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}})
	rule = v.rule(t)
	if rule == nil || rule.Change == nil || rule.Branch != "rule-5" {
		t.Fatalf("the GitHub rule is %+v", rule)
	}
	pulls := f.g.Pulls("acme/g")
	if len(pulls) != 1 || pulls[0].Head != "rule-5" || pulls[0].Title != "Rule: Keep the CLI flags short?" || pulls[0].Draft {
		t.Fatalf("the pull requests are %+v", pulls)
	}
	gText := "# Keep the CLI flags short?\n\nAnswer: yes\n\n---\nRecorded by a on " + date + "\n"
	if got := show(t, f.gRepo, "rule-5", "docs/decisions/"+date+"-keep-the-cli-flags-short.md"); got != gText {
		t.Fatalf("the GitHub rule's file is %q", got)
	}
	if f.ruleDecisions(t, f.a) != 4 {
		t.Fatalf("a holds %d rule decisions, want 4", f.ruleDecisions(t, f.a))
	}
}

func TestRecord_KeepsEarlierRules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	earlier := "docs/decisions/" + f.today() + "-use-tabs.md"
	f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{earlier: "# Use tabs?\n\nAnswer: no\n"}, "record an earlier decision")

	// The same question answered the same day gets a file of its own, and
	// so does the next one while the first is still open.
	rule := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	if want := "docs/decisions/" + f.today() + "-use-tabs-2.md"; rule == nil || rule.Path != want {
		t.Fatalf("the rule is %+v, want the path %s", rule, want)
	}
	if got := show(t, f.q, "rule-"+strconv.FormatInt(rule.ID, 10), earlier); got != "# Use tabs?\n\nAnswer: no\n" {
		t.Fatalf("the rule's branch changed the earlier decision:\n%s", got)
	}
	again := f.answer(t, f.a, f.request(t, f.task3, "Use tabs?"), map[string]any{"answer": "no", "record": map[string]any{"form": "decision"}}).rule(t)
	if want := "docs/decisions/" + f.today() + "-use-tabs-3.md"; again == nil || again.Path != want {
		t.Fatalf("the second open rule is %+v, want the path %s", again, want)
	}

	// Two ADRs proposed before either lands take two numbers.
	first := f.answer(t, f.a, f.request(t, f.task3, "Keep a changelog?"), map[string]any{"answer": "yes", "record": map[string]any{"form": "adr"}}).rule(t)
	second := f.answer(t, f.a, f.request(t, f.task3, "Sign the commits?"), map[string]any{"answer": "yes", "record": map[string]any{"form": "adr"}}).rule(t)
	if first == nil || second == nil || first.Path != "docs/adr/0004-keep-a-changelog.md" || second.Path != "docs/adr/0005-sign-the-commits.md" {
		t.Fatalf("the two ADRs are %+v and %+v, want 0004 and 0005", first, second)
	}
}

func TestRecord_CutsTheChangeTitle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	long := strings.Repeat("Should the flags stay short ", 12) + "?"
	rule := f.answer(t, f.a, f.request(t, f.task4, long), map[string]any{"answer": "yes", "record": map[string]any{"form": "adr"}}).rule(t)
	if rule == nil {
		t.Fatal("no rule for the long question")
	}
	for _, r := range f.g.RequestsTo(fakegithub.RouteCreatePull) {
		var body struct {
			Title string `json:"title"`
		}
		_ = json.Unmarshal(r.Body, &body)
		if n := utf8.RuneCountInString(body.Title); n > 200 {
			t.Fatalf("the change's title has %d characters, want at most 200", n)
		}
	}
}

func TestRecord_FailedChangeIsClosed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.g.SetError(fakegithub.RouteGraphQL, http.StatusInternalServerError, "graphql is down")
	if rule := f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "adr"}}).rule(t); rule != nil {
		t.Fatalf("a rule whose change could not be made ready: %+v", rule)
	}
	pulls := f.g.Pulls("acme/g")
	if len(pulls) != 1 || !pulls[0].Closed {
		t.Fatalf("the pull requests are %+v, want the one opened closed", pulls)
	}
}

func TestRecord_OutlivesItsTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rule := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}}).rule(t)
	did, _, _ := f.openRule(t, rule.ID)
	if r := f.s.Do(t, http.MethodPost, path("tasks", f.task3, "archive"), f.a.Key, nil); r.Status/100 != 2 {
		t.Fatalf("archiving task %d: %d %s", f.task3, r.Status, r.Body)
	}
	r := f.s.Do(t, http.MethodGet, "/api/v1/me/inbox", f.a.Key, nil)
	var inbox struct {
		NeedsYou []struct {
			ID string `json:"id"`
		} `json:"needs_you"`
	}
	r.JSON(t, &inbox)
	var ids []string
	for _, e := range inbox.NeedsYou {
		ids = append(ids, e.ID)
	}
	if !slices.Contains(ids, did) {
		t.Fatalf("the inbox %s does not hold the rule decision %s of the archived task", r.Body, did)
	}
	r = f.s.Do(t, http.MethodGet, "/api/v1/me/brief", f.a.Key, nil)
	if !strings.Contains(string(r.Body), did) {
		t.Fatalf("the brief %s does not wait on the rule decision %s", r.Body, did)
	}
}

func TestRecord_Rejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	date := f.today()
	before := f.messages(t, f.task3)
	branches := len(f.q.Branches())

	for _, record := range []any{map[string]any{"form": "wiki"}, map[string]any{}} {
		r := f.s.Do(t, http.MethodPost, path("decisions", f.d, "answer"), f.a.Key, map[string]any{"option": "approve", "record": record})
		wantError(t, r, http.StatusBadRequest, "record form must be adr, steering or decision")
		r = f.s.Do(t, http.MethodPost, path("requests", f.r, "answer"), f.a.Key, map[string]any{"answer": "yes", "record": record})
		wantError(t, r, http.StatusBadRequest, "record form must be adr, steering or decision")
	}
	if f.state(t, f.d) != "open" || f.state(t, f.r) != "open" {
		t.Fatal("a refused answer was stored")
	}
	if f.messages(t, f.task3) != before || len(f.q.Branches()) != branches {
		t.Fatal("a refused answer sent a message or pushed a branch")
	}

	// Without a comment.
	a := f.taskDecision(t, f.task1, "No comment", "Why not.")
	v := f.decide(t, f.a, a, map[string]any{"option": "approve", "record": map[string]any{"form": "decision"}})
	rule := v.rule(t)
	if rule == nil {
		t.Fatal("no rule")
	}
	if got := show(t, f.p.Repo("p--r"+strconv.FormatInt(rule.ID, 10)), rule.Branch, rule.Path); got != "# No comment\n\nAnswer: approve\n\n---\nRecorded by a on "+date+"\n" {
		t.Fatalf("the decision without a comment is %q", got)
	}
	b := f.taskDecision(t, f.task1, "Bare ADR", "Context.")
	rule = f.decide(t, f.a, b, map[string]any{"option": "abandon", "record": map[string]any{"form": "adr"}}).rule(t)
	if got := show(t, f.p.Repo("p--r"+strconv.FormatInt(rule.ID, 10)), rule.Branch, rule.Path); !strings.Contains(got, "## Decision\n\nabandon\n\n---\n") {
		t.Fatalf("the ADR without a comment is %q", got)
	}
	c := f.taskDecision(t, f.task1, "Bare steering", "Context.")
	rule = f.decide(t, f.a, c, map[string]any{"option": "approve", "record": map[string]any{"form": "steering"}}).rule(t)
	if got := show(t, f.p.Repo("p--r"+strconv.FormatInt(rule.ID, 10)), rule.Branch, rule.Path); got != "- Bare steering: approve (a, "+date+")\n" {
		t.Fatalf("the steering without a comment is %q", got)
	}

	// A rule decision takes no record.
	did, _, _ := f.openRule(t, rule.ID)
	r := f.s.Do(t, http.MethodPost, path("decisions", did, "answer"), f.a.Key, map[string]any{"option": "discard", "record": map[string]any{"form": "adr"}})
	wantError(t, r, http.StatusBadRequest, "record does not apply to a rule decision")
	if f.state(t, did) != "open" {
		t.Fatal("the rule decision was answered")
	}
}

func TestRecord_Fails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// wantNoRule checks the answer stored with rule null and no rule
	// decision asked.
	wantNoRule := func(t *testing.T, v answered, id string, decisionsBefore int) {
		t.Helper()
		if v.rule(t) != nil || string(v.Rule) != "null" {
			t.Fatalf("the answer's rule is %q, want null", v.Rule)
		}
		if f.state(t, id) != "answered" {
			t.Fatal("the answer was not stored")
		}
		if got := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'rule'`); got != decisionsBefore {
			t.Fatalf("%d rule decisions, want %d", got, decisionsBefore)
		}
	}
	// wantNotice checks the notice starting with prefix among the notices.
	wantNotice := func(t *testing.T, notices []string, prefix string) {
		t.Helper()
		for _, n := range notices {
			if strings.HasPrefix(n, prefix) && len(n) > len(prefix) {
				return
			}
		}
		t.Fatalf("no notice %q...: %q", prefix, notices)
	}
	rules := func() int { return f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'rule'`) }

	t.Run("push", func(t *testing.T) {
		gitrepo.RefusePushes(f.q.Dir, true)
		defer gitrepo.RefusePushes(f.q.Dir, false)
		n := rules()
		v := f.answer(t, f.a, f.r, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}})
		wantNoRule(t, v, f.r, n)
		wantNotice(t, f.taskNotices(t, f.task3), "rule not written: push failed: ")
		if ns := f.taskNotices(t, f.task3); !strings.Contains(strings.Join(ns, "\n"), "pushes to this repository are refused") {
			t.Fatalf("the notice lacks git's message: %q", ns)
		}
	})
	t.Run("fork", func(t *testing.T) {
		f.p.FailForks(true)
		defer f.p.FailForks(false)
		n := rules()
		v := f.decide(t, f.a, f.d, map[string]any{"option": "revise", "comment": "smaller", "record": map[string]any{"form": "decision"}})
		wantNoRule(t, v, f.d, n)
		wantNotice(t, f.itemNotices(t, f.item1), "rule not written: fork failed: ")
	})
	t.Run("change opening", func(t *testing.T) {
		f.g.FailPulls(http.StatusUnprocessableEntity)
		defer f.g.FailPulls(0)
		n := rules()
		v := f.answer(t, f.a, f.r4, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}})
		wantNoRule(t, v, f.r4, n)
		wantNotice(t, f.taskNotices(t, f.task4), "rule not written: change opening failed: ")
	})
	t.Run("write", func(t *testing.T) {
		f.q.Commit(t, gitrepo.DefaultBranch, map[string]string{".specs/steering.md/x": "x\n"}, "steering is a directory")
		id := f.request(t, f.task3, "Write it?")
		n := rules()
		v := f.answer(t, f.a, id, map[string]any{"answer": "yes", "record": map[string]any{"form": "steering"}})
		wantNoRule(t, v, id, n)
		wantNotice(t, f.taskNotices(t, f.task3), "rule not written: write failed: ")
	})
	t.Run("clone", func(t *testing.T) {
		// A port nothing listens on.
		f.exec(t, `UPDATE outpost_workspaces SET repo = 'http://127.0.0.1:1/repo.git' WHERE name = 'q'`)
		defer f.exec(t, `UPDATE outpost_workspaces SET repo = ? WHERE name = 'q'`, f.qURL)
		id := f.request(t, f.task3, "Clone it?")
		n := rules()
		v := f.answer(t, f.a, id, map[string]any{"answer": "yes", "record": map[string]any{"form": "decision"}})
		wantNoRule(t, v, id, n)
		wantNotice(t, f.taskNotices(t, f.task3), "rule not written: clone failed: ")
	})
}
