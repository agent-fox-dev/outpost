package items_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// reviewerModel is the reviewer model of the review fixture's workspace w.
const reviewerModel = "claude-reviewer-1"

// versionReviewLine begins the prompt of a version's reviewer.
const versionReviewLine = "Review the implementation of the specification package"

// reviewCheck is the name of Outpost's review check on the hub.
const reviewCheck = "outpost-review"

// newReviewFixture is the implement fixture whose workspace w also has
// the reviewer model reviewerModel.
func newReviewFixture(t *testing.T) *fixture {
	t.Helper()
	f := newImplementFixture(t)
	f.exec(t, `UPDATE outpost_workspaces SET models = ? WHERE id = ?`,
		`{"implementer":{"model":"`+implementerModel+`"},"reviewer":{"model":"`+reviewerModel+`"}}`, f.wID)
	return f
}

// reviewView is a version's checks as GET /api/v1/items/{n}/versions
// shows them.
type reviewView struct {
	Version       int    `json:"version"`
	SHA           string `json:"sha"`
	Gate          string `json:"gate"`
	Review        string `json:"review"`
	ReviewSummary string `json:"review_summary"`
}

// reviews are item n's versions' checks as A reads them.
func (f *fixture) reviews(t *testing.T, n int64) []reviewView {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/versions", f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("versions of item %d: %d %s", n, r.Status, r.Body)
	}
	var out []reviewView
	r.JSON(t, &out)
	return out
}

// reviewQueue writes the fake reviewer's answers in item n's HOME.
func (f *fixture) reviewQueue(t *testing.T, n int64, answers ...agenttest.ReviewAnswer) {
	t.Helper()
	f.script(t, n, agenttest.ReviewFile, answers)
}

// versionReviews are the prompts of item n's version reviews, in order.
func (f *fixture) versionReviews(n int64) []string {
	var out []string
	for _, p := range f.prompts(n) {
		if strings.HasPrefix(p, versionReviewLine) {
			out = append(out, p)
		}
	}
	return out
}

// passing and failing are gate results.
var (
	passing = agenttest.Gate{Verdict: "pass"}
	failing = agenttest.Gate{Verdict: "fail", Commands: []agenttest.GateCommand{{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: "FAIL: TestGreeting"}}}
)

// reworks are n rework entries of the fake implementer, each changing
// the work.
func reworks(n int) []agenttest.AfImpl {
	out := []agenttest.AfImpl{{Files: greeting("hello"), Done: true}}
	for i := 1; i <= n; i++ {
		out = append(out, agenttest.AfImpl{Files: greeting(fmt.Sprintf("hello %d", i))})
	}
	return out
}

// landed waits until item n is landing.
func (f *fixture) landed(t *testing.T, n int64) {
	t.Helper()
	eventually(t, 60*time.Second, fmt.Sprintf("item %d is landing", n), func() bool { return f.item(t, n).State == items.StateLanding })
}

// decisionsOf counts item n's decisions of the kind.
func (f *fixture) decisionsOf(t *testing.T, n int64, kind string) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'decision' AND kind = ? AND item_ref = ?`, kind, strconv.FormatInt(n, 10))
}

// disagreement waits for item n's open review_disagreement to A, checks
// its options, and answers its body.
func (f *fixture) disagreement(t *testing.T, n int64) string {
	t.Helper()
	var body, options string
	eventually(t, 60*time.Second, fmt.Sprintf("item %d's review_disagreement", n), func() bool {
		return f.DB().SqlDB.QueryRow(`SELECT body, options FROM outpost_asks WHERE type = 'decision' AND kind = 'review_disagreement'
			AND item_ref = ? AND state = 'open' AND to_id = ?`, strconv.FormatInt(n, 10), f.a.ID).Scan(&body, &options) == nil
	})
	var opts []string
	if err := json.Unmarshal([]byte(options), &opts); err != nil ||
		!slices.Equal(opts, []string{"side_with_reviewer", "side_with_implementer", "abandon", "take_over"}) {
		t.Fatalf("the review_disagreement's options are %s", options)
	}
	return body
}

// objections is item n's review_objections column.
func (f *fixture) objections(t *testing.T, n int64) int {
	t.Helper()
	return f.count(t, `SELECT review_objections FROM outpost_items WHERE number = ?`, n)
}

// findingsJSON is the findings file k of item n's rework as written,
// once it parses.
func (f *fixture) findingsJSON(t *testing.T, n int64, k int) []byte {
	t.Helper()
	path := filepath.Join(f.home(n), ".outpost", fmt.Sprintf("findings-%d.json", k))
	var data []byte
	eventually(t, 60*time.Second, "the findings file "+path, func() bool {
		var err error
		data, err = os.ReadFile(path)
		var v []any
		return err == nil && json.Unmarshal(data, &v) == nil
	})
	return data
}

// validFindings checks the findings file against the vendored
// af-impl-findings.v1 schema: the keywords the schema uses, read from it.
func validFindings(t *testing.T, data []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "af-impl-findings.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		MinItems int `json:"minItems"`
		Defs     struct {
			Finding struct {
				Properties map[string]struct {
					Type      string   `json:"type"`
					Enum      []string `json:"enum"`
					MinLength int      `json:"minLength"`
					Minimum   *float64 `json:"minimum"`
					Pattern   string   `json:"pattern"`
				} `json:"properties"`
				Required          []string            `json:"required"`
				Additional        *bool               `json:"additionalProperties"`
				DependentRequired map[string][]string `json:"dependentRequired"`
			} `json:"finding"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	var findings []map[string]any
	if err := json.Unmarshal(data, &findings); err != nil {
		t.Fatalf("the findings file is not an array of objects: %s", data)
	}
	if len(findings) < schema.MinItems {
		t.Fatalf("the findings file has %d findings, want at least %d", len(findings), schema.MinItems)
	}
	def := schema.Defs.Finding
	ids := map[string]bool{}
	for _, fd := range findings {
		for _, k := range def.Required {
			if _, ok := fd[k]; !ok {
				t.Fatalf("the finding %v lacks %s", fd, k)
			}
		}
		for k, v := range fd {
			p, ok := def.Properties[k]
			if !ok && def.Additional != nil && !*def.Additional {
				t.Fatalf("the finding %v has the member %s the schema does not allow", fd, k)
			}
			switch p.Type {
			case "string":
				s, ok := v.(string)
				if !ok || len([]rune(s)) < p.MinLength || (len(p.Enum) > 0 && !slices.Contains(p.Enum, s)) ||
					(p.Pattern != "" && !regexp.MustCompile(p.Pattern).MatchString(s)) {
					t.Fatalf("the finding %v's %s is not a valid string", fd, k)
				}
			case "integer":
				x, ok := v.(float64)
				if !ok || x != float64(int64(x)) || (p.Minimum != nil && x < *p.Minimum) {
					t.Fatalf("the finding %v's %s is not a valid integer", fd, k)
				}
			case "boolean":
				if _, ok := v.(bool); !ok {
					t.Fatalf("the finding %v's %s is not a boolean", fd, k)
				}
			}
			for _, dep := range def.DependentRequired[k] {
				if _, ok := fd[dep]; !ok {
					t.Fatalf("the finding %v has %s without %s", fd, k, dep)
				}
			}
		}
		id, _ := fd["id"].(string)
		if ids[id] {
			t.Fatalf("the id %s repeats in %s", id, data)
		}
		ids[id] = true
	}
}

// decodeFindings decodes a findings file.
func decodeFindings(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReview_Version(t *testing.T) {
	t.Parallel()

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		f := newReviewFixture(t)
		f.gateQueue(t, 1, passing)
		f.reviewQueue(t, 1, agree)
		f.afImpl(t, 1, agenttest.AfImpl{Files: greeting("hello"), Done: true})
		failed := f.readyItem(t, "", "01")
		f.gateQueue(t, failed, failing)
		f.reviewQueue(t, failed, agree)
		f.afImpl(t, failed, agenttest.AfImpl{Files: greeting("broken"), Done: true})
		long := f.readyItem(t, "", "01")
		first, second := repeat("a", 1500), repeat("b", 1000)
		f.gateQueue(t, long, passing)
		f.reviewQueue(t, long, object(first, second))
		f.afImpl(t, long, agenttest.AfImpl{Files: greeting("long"), Done: true})
		unreadable := f.readyItem(t, "", "01")
		f.gateQueue(t, unreadable, passing)
		f.reviewQueue(t, unreadable, agenttest.ReviewAnswer{Raw: "not a verdict"}, agenttest.ReviewAnswer{Raw: "still not one"})
		f.afImpl(t, unreadable, agenttest.AfImpl{Files: greeting("unread"), Done: true})

		f.landed(t, 1)
		v := f.reviews(t, 1)[0]
		execs := f.claudeExecs(1)
		if len(execs) != 2 {
			t.Fatalf("item 1 ran %d agents, want the implementer and the reviewer", len(execs))
		}
		if cmd := execs[1].Cmd; slices.Contains(cmd, "--resume") || flag(cmd, "--model") != reviewerModel {
			t.Fatalf("the reviewer ran %q, want a fresh session of %s", cmd, reviewerModel)
		}
		prompts := f.versionReviews(1)
		if len(prompts) != 1 {
			t.Fatalf("item 1 had %d version reviews, want 1", len(prompts))
		}
		base := f.repoW.Head("main")
		for _, want := range []string{".specs/02_greeting", base, v.SHA, `"verdict"`, `"findings"`, `"file"`, `"line"`, `"criterion"`} {
			if !strings.Contains(prompts[0], want) {
				t.Fatalf("the reviewer's prompt %q does not name %s", prompts[0], want)
			}
		}
		if v.Review != "passed" {
			t.Fatalf("item 1's review is %s, want passed", v.Review)
		}

		// The review runs after a failed gate too.
		eventually(t, 60*time.Second, "the failed version is reviewed", func() bool { return len(f.versionReviews(failed)) == 1 })

		// An objection's summary holds the first 2000 characters of its
		// findings' texts.
		eventually(t, 60*time.Second, "the long review", func() bool { return f.reviews(t, long)[0].Review == "failed" })
		if got, want := f.reviews(t, long)[0].ReviewSummary, (first + "\n" + second)[:2000]; got != want {
			t.Fatalf("the review's summary has %d characters, want the first 2000 of the findings' texts", len([]rune(got)))
		}

		// An unreadable answer is asked once more, then fails the review,
		// whose retry reviews again.
		eventually(t, 60*time.Second, "the unreadable review fails", func() bool {
			return len(f.openDecisions(t, unreadable, "session_failed", f.a.ID)) == 1
		})
		if got := f.openDecisions(t, unreadable, "session_failed", f.a.ID)[0]; got != "the reviewer's answer could not be read" {
			t.Fatalf("the review failed with %q", got)
		}
		if it := f.item(t, unreadable); it.FailedStep != items.StepCodeReview {
			t.Fatalf("the failed step is %q, want code_review", it.FailedStep)
		}
		if got := len(f.versionReviews(unreadable)); got != 2 {
			t.Fatalf("the unreadable review was asked %d times, want 2", got)
		}
		f.answerDecision(t, unreadable, "session_failed", "retry")
		f.landed(t, unreadable)
		if got := len(f.versionReviews(unreadable)); got != 3 {
			t.Fatalf("the retried review was asked %d times in all, want 3", got)
		}
	})

	t.Run("parley", func(t *testing.T) {
		t.Parallel()
		f := newReviewFixture(t)
		p := f.parleyWorkspace(t)
		agreed := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		objected := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		for _, n := range []int64{agreed.Number, objected.Number} {
			f.gateQueue(t, n, passing)
			f.afImpl(t, n, agenttest.AfImpl{Files: greeting("hello"), Done: true})
		}
		f.reviewQueue(t, agreed.Number, agree)
		f.reviewQueue(t, objected.Number, agenttest.ReviewAnswer{Verdict: "object", Findings: []agenttest.ReviewFinding{
			{Text: "use a constant", File: "greeting.txt", Line: 1}, {Text: "say hello"}}})

		for _, tc := range []struct {
			n               int64
			status, summary string
		}{{agreed.Number, "passed", ""}, {objected.Number, "failed", "use a constant\nsay hello"}} {
			eventually(t, 60*time.Second, fmt.Sprintf("item %d is reviewed", tc.n), func() bool {
				v := f.reviews(t, tc.n)
				return len(v) == 1 && v[0].Review != "pending"
			})
			c := f.item(t, tc.n).Change
			// The result is stored, then reported.
			var got []fakeparley.CheckReport
			eventually(t, 10*time.Second, "the review's report", func() bool {
				got = nil
				for _, r := range p.CheckReports("web") {
					if c != nil && r.Change == c.Number && r.Name == reviewCheck && r.Status != "pending" {
						got = append(got, r)
					}
				}
				return len(got) >= 1
			})
			if len(got) != 1 || got[0].Status != tc.status || (tc.summary != "" && got[0].Summary != tc.summary) {
				t.Fatalf("item %d's review reports %+v, want %s %q", tc.n, got, tc.status, tc.summary)
			}
		}

		// The objection's findings keep their file and line.
		got := decodeFindings(t, f.findingsJSON(t, objected.Number, 1))
		if len(got) != 2 || got[0]["id"] != "R1-1" || got[0]["file"] != "greeting.txt" || got[0]["line"] != float64(1) ||
			got[1]["id"] != "R1-2" || got[1]["file"] != nil {
			t.Fatalf("the rework's findings %v, want R1-1 with greeting.txt:1 and R1-2", got)
		}
	})
}

func TestRework(t *testing.T) {
	t.Parallel()
	f := newReviewFixture(t)

	// Both checks fail: the rework gets both, and a pending note.
	f.reviewQueue(t, 1, agenttest.ReviewAnswer{Verdict: "object", Findings: []agenttest.ReviewFinding{
		{Text: "name it hello", File: "greeting.txt", Line: 2}}})
	f.afImpl(t, 1, agenttest.AfImpl{Files: greeting("hello"), Done: true}, agenttest.AfImpl{Files: greeting("hello, fixed")})
	// Replies to an objection the rework did not change anything for.
	replied := f.readyItem(t, "", "01")
	f.gateQueue(t, replied, passing)
	f.reviewQueue(t, replied, object("name it hello"), agree)
	f.afImpl(t, replied, agenttest.AfImpl{Files: greeting("hello"), Done: true}, agenttest.AfImpl{Outcome: "nothing_changed",
		Replies: []agenttest.AfImplReply{{ID: "R1-1", Action: "declined", Text: "the name is the spec's"}}})
	gateOnly := f.readyItem(t, "", "01")
	f.gateQueue(t, gateOnly, failing)
	f.reviewQueue(t, gateOnly, agree)
	f.afImpl(t, gateOnly, agenttest.AfImpl{Files: greeting("hello"), Done: true})
	reviewOnly := f.readyItem(t, "", "01")
	f.gateQueue(t, reviewOnly, passing)
	f.reviewQueue(t, reviewOnly, object("say hello"))
	f.afImpl(t, reviewOnly, agenttest.AfImpl{Files: greeting("hello"), Done: true})
	stillFails := f.readyItem(t, "", "01")
	f.gateQueue(t, stillFails, failing)
	f.reviewQueue(t, stillFails, agree)
	f.afImpl(t, stillFails, agenttest.AfImpl{Files: greeting("hello"), Done: true}, agenttest.AfImpl{Outcome: "nothing_changed"})

	// The note is added once the implementer ended, and the gate waits for
	// its result until then.
	eventually(t, 30*time.Second, "item 1 is counted", func() bool { return len(f.reviews(t, 1)) == 1 })
	if r := f.Do(t, http.MethodPost, "/api/v1/items/1/notes", f.b.Key, map[string]any{"text": "use tabs"}); r.Status != http.StatusCreated {
		t.Fatalf("note: %d %s", r.Status, r.Body)
	}
	f.gateQueue(t, 1, failing, passing)

	eventually(t, 60*time.Second, "item 1's rework", func() bool { return len(f.prompts(1)) >= 3 })
	if got := f.prompts(1)[2]; got != reworkPrompt(1) {
		t.Fatalf("the rework's prompt is %q, want %q", got, reworkPrompt(1))
	}
	data := f.findingsJSON(t, 1, 1)
	validFindings(t, data)
	got := decodeFindings(t, data)
	want := []map[string]any{
		{"id": "G1-1", "source": "gate", "text": "the gate failed", "output": "FAIL: TestGreeting"},
		{"id": "R1-1", "source": "review", "text": "name it hello", "file": "greeting.txt", "line": float64(2)},
		{"id": "N1", "source": "person", "text": "use tabs"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the rework's findings %v, want %v", got, want)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_notes WHERE subject_kind = 'item' AND subject_ref = '1' AND state = 'delivered'`); c != 1 {
		t.Fatalf("%d of item 1's notes delivered, want 1", c)
	}
	// The rework's version is gated and reviewed in turn.
	f.landed(t, 1)
	if v := f.reviews(t, 1); len(v) != 2 || v[1].Gate != "passed" || v[1].Review != "passed" {
		t.Fatalf("item 1's versions %+v, want a second one passing", v)
	}

	// A rework that changed nothing has the same version reviewed again,
	// with its replies.
	f.landed(t, replied)
	if v := f.reviews(t, replied); len(v) != 1 {
		t.Fatalf("item %d has %d versions, want 1", replied, len(v))
	}
	prompts := f.versionReviews(replied)
	if len(prompts) != 2 || !strings.Contains(prompts[1], "the name is the spec's") || !strings.Contains(prompts[1], "R1-1") ||
		!strings.Contains(prompts[1], f.reviews(t, replied)[0].SHA) {
		t.Fatalf("the second review's prompts %q, want the first version again with the replies", prompts)
	}
	found := false
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, replied) {
		found = found || (e["event"] == "rereview" && e["from"] == "implementing" && e["to"] == "reviewing")
	}
	if !found {
		t.Fatalf("no rereview event: %v", f.itemEvents(t, f.a.ID, items.EventTypeState, replied))
	}

	// A failed gate alone gives a rework of the gate's finding, and the
	// item does not land.
	data = f.findingsJSON(t, gateOnly, 1)
	validFindings(t, data)
	if got := decodeFindings(t, data); len(got) != 1 || got[0]["id"] != "G1-1" {
		t.Fatalf("the gate-only rework's findings %v, want G1-1 alone", got)
	}
	if it := f.item(t, gateOnly); it.State != items.StateImplementing {
		t.Fatalf("item %d is %s, want implementing", gateOnly, it.State)
	}

	// An objection alone gives a rework of the review's finding.
	data = f.findingsJSON(t, reviewOnly, 1)
	validFindings(t, data)
	if got := decodeFindings(t, data); len(got) != 1 || got[0]["id"] != "R1-1" || got[0]["text"] != "say hello" {
		t.Fatalf("the review-only rework's findings %v, want R1-1 alone", got)
	}

	// With the gate failed, a rework that changed nothing fails, and
	// the version is not reviewed again.
	eventually(t, 60*time.Second, "the unchanged rework fails", func() bool {
		return len(f.openDecisions(t, stillFails, "session_failed", f.a.ID)) == 1
	})
	if got := f.openDecisions(t, stillFails, "session_failed", f.a.ID)[0]; got != "the rework changed nothing and the gate still fails" {
		t.Fatalf("the rework failed with %q", got)
	}
	if got := len(f.versionReviews(stillFails)); got != 1 {
		t.Fatalf("item %d was reviewed %d times, want once", stillFails, got)
	}
}

func TestReview_BothPass(t *testing.T) {
	t.Parallel()
	f := newReviewFixture(t)
	f.gateQueue(t, 1, passing)
	f.reviewQueue(t, 1, agree)
	f.afImpl(t, 1, agenttest.AfImpl{Files: greeting("hello"), Done: true})
	f.landed(t, 1)
	found := false
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, 1) {
		found = found || (e["to"] == "landing" && e["from"] == "reviewing" && e["event"] == "passed")
	}
	if !found {
		t.Fatalf("no item.state event to landing: %v", f.itemEvents(t, f.a.ID, items.EventTypeState, 1))
	}
	if v := f.reviews(t, 1); len(v) != 1 || v[0].Gate != "passed" || v[0].Review != "passed" {
		t.Fatalf("item 1's versions %+v, want one with both checks passed", v)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'decision' AND item_ref = '1'`); c != 0 {
		t.Fatalf("item 1 has %d decisions, want none", c)
	}
}

func TestReview_Disagreement(t *testing.T) {
	t.Parallel()
	f := newReviewFixture(t)
	three := func(n int64, gates ...agenttest.Gate) {
		f.gateQueue(t, n, gates...)
		f.reviewQueue(t, n, object("first"), object("second"), object("third one", "third two"))
		f.afImpl(t, n, reworks(2)...)
	}
	// Three objections in a row; the owner sides with the implementer.
	three(1, passing, passing, passing)
	// An agreement restarts the count.
	restarted := f.readyItem(t, "", "01")
	f.gateQueue(t, restarted, passing, passing, failing, passing, passing, passing)
	f.reviewQueue(t, restarted, object("1"), object("2"), agree, object("3"), object("4"), agree)
	f.afImpl(t, restarted, reworks(5)...)
	// Siding with the reviewer reworks, and the count restarts.
	reviewer := f.readyItem(t, "", "01")
	f.gateQueue(t, reviewer, passing, passing, passing, passing, passing, passing)
	f.reviewQueue(t, reviewer, object("1"), object("2"), object("3"), object("4"), object("5"), agree)
	f.afImpl(t, reviewer, reworks(5)...)
	abandoned := f.readyItem(t, "", "01")
	three(abandoned, passing, passing, passing)
	taken := f.readyItem(t, "", "01")
	three(taken, passing, passing, passing)
	// Siding with the implementer while the gate failed reworks the gate's
	// findings alone.
	gateFailed := f.readyItem(t, "", "01")
	three(gateFailed, passing, passing, failing)
	// Re-reviews of the same version count.
	rereviewed := f.readyItem(t, "", "01")
	f.gateQueue(t, rereviewed, passing)
	f.reviewQueue(t, rereviewed, object("first"), object("second"), object("third"))
	f.afImpl(t, rereviewed, agenttest.AfImpl{Files: greeting("hello"), Done: true}, agenttest.AfImpl{Outcome: "nothing_changed"},
		agenttest.AfImpl{Outcome: "nothing_changed"})

	body := f.disagreement(t, 1)
	if !strings.Contains(body, "third one") || !strings.Contains(body, "third two") {
		t.Fatalf("the disagreement's body %q does not list the third review's findings", body)
	}
	if f.objections(t, 1) != 3 || len(f.reviews(t, 1)) != 3 {
		t.Fatalf("item 1 has %d objections over %d versions, want 3 over 3", f.objections(t, 1), len(f.reviews(t, 1)))
	}
	f.answerDecision(t, 1, "review_disagreement", "side_with_implementer")
	f.landed(t, 1)
	if v := f.reviews(t, 1)[2]; v.Review != "passed" || v.ReviewSummary != "accepted by a" {
		t.Fatalf("the third version's review %+v, want passed, accepted by a", v)
	}
	found := false
	for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, 1) {
		found = found || (e["to"] == "landing" && e["event"] == "accepted")
	}
	if !found {
		t.Fatalf("no accepted event: %v", f.itemEvents(t, f.a.ID, items.EventTypeState, 1))
	}

	f.landed(t, restarted)
	if c := f.decisionsOf(t, restarted, "review_disagreement"); c != 0 {
		t.Fatalf("item %d raised %d disagreements, want none", restarted, c)
	}

	f.disagreement(t, reviewer)
	f.answerDecision(t, reviewer, "review_disagreement", "side_with_reviewer")
	f.landed(t, reviewer)
	if c := f.decisionsOf(t, reviewer, "review_disagreement"); c != 1 {
		t.Fatalf("item %d raised %d disagreements, want 1", reviewer, c)
	}
	if v := f.reviews(t, reviewer); len(v) != 6 {
		t.Fatalf("item %d has %d versions, want 6", reviewer, len(v))
	}

	f.disagreement(t, abandoned)
	f.answerDecision(t, abandoned, "review_disagreement", "abandon")
	eventually(t, 20*time.Second, "the item is abandoned", func() bool { return f.item(t, abandoned).State == items.StateAbandoned })

	f.disagreement(t, taken)
	f.answerDecision(t, taken, "review_disagreement", "take_over")
	eventually(t, 20*time.Second, "the item is taken over", func() bool { return f.item(t, taken).Hold == "taken_over" })

	f.disagreement(t, gateFailed)
	f.answerDecision(t, gateFailed, "review_disagreement", "side_with_implementer")
	data := f.findingsJSON(t, gateFailed, 3)
	validFindings(t, data)
	if got := decodeFindings(t, data); len(got) != 1 || got[0]["id"] != "G3-1" {
		t.Fatalf("the rework's findings %v, want G3-1 alone", got)
	}
	if v := f.reviews(t, gateFailed)[2]; v.Review != "passed" || v.ReviewSummary != "accepted by a" {
		t.Fatalf("the third version's review %+v, want passed, accepted by a", v)
	}
	if it := f.item(t, gateFailed); it.State != items.StateImplementing {
		t.Fatalf("item %d is %s, want implementing", gateFailed, it.State)
	}

	f.disagreement(t, rereviewed)
	if v := f.reviews(t, rereviewed); len(v) != 1 || f.objections(t, rereviewed) != 3 {
		t.Fatalf("item %d has %d versions and %d objections, want 1 and 3", rereviewed, len(v), f.objections(t, rereviewed))
	}
}
