package items_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// versionView is an element of GET /api/v1/items/{n}/versions.
type versionView struct {
	Version    int    `json:"version"`
	SHA        string `json:"sha"`
	HubVersion *int   `json:"hub_version"`
	Gate       string `json:"gate"`
	Review     string `json:"review"`
	CreatedAt  string `json:"created_at"`
}

// versions are item n's versions as A reads them.
func (f *fixture) versions(t *testing.T, n int64) []versionView {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/versions", f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("versions of item %d: %d %s", n, r.Status, r.Body)
	}
	var out []versionView
	r.JSON(t, &out)
	return out
}

// afImpl writes the fake implementer's queue in item n's HOME.
func (f *fixture) afImpl(t *testing.T, n int64, entries ...agenttest.AfImpl) {
	t.Helper()
	f.script(t, n, agenttest.AfImplFile, entries)
}

// greeting is a file of the implementer's work.
func greeting(text string) map[string]*string {
	return map[string]*string{"greeting.txt": agenttest.Text(text + "\n")}
}

// hasNotice reports whether item n's thread holds the notice want.
func (f *fixture) hasNotice(t *testing.T, n int64, want string) bool {
	t.Helper()
	return slices.Contains(f.threadTexts(t, n), want)
}

// noticesContaining are item n's notices that contain s.
func (f *fixture) noticesContaining(t *testing.T, n int64, s string) []string {
	t.Helper()
	var out []string
	for _, text := range f.threadTexts(t, n) {
		if strings.Contains(text, s) {
			out = append(out, text)
		}
	}
	return out
}

// openDecisions are the bodies of item n's open decisions of the kind to
// the member, failing the test unless their options are retry, abandon
// and take_over.
func (f *fixture) openDecisions(t *testing.T, n int64, kind, to string) []string {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT body, options FROM outpost_asks WHERE type = 'decision' AND kind = ?
		AND item_ref = ? AND state = 'open' AND to_id = ?`, kind, strconv.FormatInt(n, 10), to)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body, options string
		if err := rows.Scan(&body, &options); err != nil {
			t.Fatal(err)
		}
		var opts []string
		if err := json.Unmarshal([]byte(options), &opts); err != nil || !slices.Equal(opts, []string{"retry", "abandon", "take_over"}) {
			t.Fatalf("a %s decision's options are %s, want retry, abandon, take_over", kind, options)
		}
		out = append(out, body)
	}
	return out
}

// answerDecision answers item n's open decision of the kind as A.
func (f *fixture) answerDecision(t *testing.T, n int64, kind, option string) {
	t.Helper()
	var id string
	if err := f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_asks WHERE type = 'decision' AND kind = ?
		AND item_ref = ? AND state = 'open'`, kind, strconv.FormatInt(n, 10)).Scan(&id); err != nil {
		t.Fatalf("no open %s decision of item %d: %v", kind, n, err)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", f.a.Key, map[string]any{"option": option}); r.Status != http.StatusOK {
		t.Fatalf("answering %s: %d %s", option, r.Status, r.Body)
	}
}

// reworkItem stores the next item of A on w implementing, its first
// version counted at the head of its branch with the gate failed and the
// review passed, the findings given, and its rework due, and answers its
// number. Its branch holds the active package 02_greeting, task 1 pending.
func (f *fixture) reworkItem(t *testing.T, findings []items.Finding) int64 {
	t.Helper()
	var n int64
	if err := f.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	head := f.repoW.Commit(t, items.Branch(n), specPackage(".specs", "02", "greeting", "active", []string{"01"}, ""), "specify 02_greeting")
	pkg, _ := json.Marshal(items.Package{SpecID: "02", SpecName: "greeting", SpecDir: ".specs/02_greeting",
		Title: "Package 02", Status: "active", Head: head})
	raw, _ := json.Marshal(findings)
	now := "2026-12-01T00:00:00.000Z"
	f.exec(t, `INSERT INTO outpost_item_versions (item_number, version, sha, gate, review, created_at)
		VALUES (?, 1, ?, 'failed', 'passed', ?)`, n, head, now)
	f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, package, package_number,
		branch, base_sha, findings, step_due, created_at, updated_at)
		VALUES (?, ?, 'feature', ?, 'Build package 02', 'implementing', ?, ?, '02', ?, ?, ?, 'rework', ?, ?)`,
		n, f.wID, "Item "+strconv.FormatInt(n, 10), f.a.ID, string(pkg), items.Branch(n), head, string(raw), now, now)
	return n
}

// reworkPrompt is the rework's prompt of the package 02_greeting with
// findings file k.
func reworkPrompt(k int) string {
	return fmt.Sprintf("/af-impl .specs/02_greeting --unattended --rework /outpost/home/.outpost/findings-%d.json --result /outpost/home/.outpost/af-impl-result.json", k)
}

func TestVersions_Counted(t *testing.T) {
	t.Parallel()

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		f.afImpl(t, 1, agenttest.AfImpl{Files: greeting("hello"), Done: true})
		// A session's claim never counts: a complete outcome with the
		// tasks not done, a task left in progress, or a push of the
		// commit before the done marks gives no version.
		claimed := f.readyItem(t, "", "01")
		f.afImpl(t, claimed, agenttest.AfImpl{Files: greeting("claimed"), Done: false})
		inProgress := f.readyItem(t, "", "01")
		f.afImpl(t, inProgress, agenttest.AfImpl{Files: greeting("half"), Done: "in_progress"})
		stale := f.readyItem(t, "", "01")
		f.afImpl(t, stale, agenttest.AfImpl{Outcome: "push_stale", Files: greeting("stale"), Done: true})

		eventually(t, 30*time.Second, "item 1 is counted", func() bool { return len(f.versions(t, 1)) == 1 })
		v := f.versions(t, 1)[0]
		if v.Version != 1 || v.SHA != f.repoW.Head("item-1") || v.HubVersion != nil || v.Gate != "pending" ||
			v.Review != "pending" || v.CreatedAt == "" {
			t.Fatalf("item 1's version %+v, want 1 at %s, no hub version, gate and review pending", v, f.repoW.Head("item-1"))
		}
		eventually(t, 20*time.Second, "item 1 is reviewing", func() bool { return f.item(t, 1).State == items.StateReviewing })
		found := false
		for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, 1) {
			found = found || (e["from"] == "implementing" && e["to"] == "reviewing" && e["event"] == "counted")
		}
		if !found {
			t.Fatalf("no item.state event of the count: %v", f.itemEvents(t, f.a.ID, items.EventTypeState, 1))
		}
		// Git has no draft changes: the item has none, and no notice says so.
		if c := f.item(t, 1).Change; c != nil {
			t.Fatalf("item 1 on Git has the change %+v", c)
		}
		if got := f.noticesContaining(t, 1, "change"); len(got) != 0 {
			t.Fatalf("item 1 on Git has the notices %q", got)
		}

		for _, n := range []int64{claimed, inProgress, stale} {
			eventually(t, 30*time.Second, fmt.Sprintf("item %d's session ends", n), func() bool {
				return len(f.openDecisions(t, n, "session_failed", f.a.ID)) == 1
			})
			if got := f.versions(t, n); len(got) != 0 {
				t.Fatalf("item %d has the versions %+v, want none", n, got)
			}
			if got := f.openDecisions(t, n, "session_failed", f.a.ID); got[0] != "task 1 is not done" {
				t.Fatalf("item %d failed with %q, want task 1 is not done", n, got[0])
			}
		}
	})

	t.Run("parley", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		p := f.parleyWorkspace(t)
		web := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		n := web.Number
		// The review objects to the first version, and the rework gives a
		// second one.
		f.gateQueue(t, n, agenttest.Gate{Verdict: "pass"}, agenttest.Gate{Verdict: "pass"})
		f.reviewQueue(t, n, object("say it again"))
		f.afImpl(t, n, agenttest.AfImpl{Files: greeting("hello"), Done: true}, agenttest.AfImpl{Files: greeting("hello again")})
		fork := "web--i" + strconv.FormatInt(n, 10)
		branch := items.Branch(n)

		eventually(t, 30*time.Second, "the item is counted", func() bool { return len(f.versions(t, n)) >= 1 })
		v := f.versions(t, n)[0]
		head := gitOut(t, p.Repo(fork), "rev-parse", branch+"~1")
		if len(f.versions(t, n)) == 1 {
			head = p.Repo(fork).Head(branch)
		}
		changes := p.Changes("web")
		if len(changes) != 1 || changes[0].SourceWorkspace != fork || changes[0].SourceBranch != branch {
			t.Fatalf("the hub's changes %+v, want the draft change opened from %s's %s", changes, fork, branch)
		}
		if v.SHA != head || v.HubVersion == nil || *v.HubVersion != 1 {
			t.Fatalf("the version %+v, want %s with the change's version 1", v, head)
		}
		if changes[0].State != "open" || len(p.RequestsTo(fakeparley.RouteUpdateChange)) != 1 {
			t.Fatalf("the change is %s after %d PATCHes, want open after one", changes[0].State, len(p.RequestsTo(fakeparley.RouteUpdateChange)))
		}
		c := f.item(t, n).Change
		if c == nil || c.Number != changes[0].Number || c.Draft {
			t.Fatalf("the item's change %+v, want change %d, not a draft", c, changes[0].Number)
		}

		// A second version gets the change's next version, and the change
		// is not marked ready again.
		eventually(t, 30*time.Second, "the second version is counted", func() bool { return len(f.versions(t, n)) == 2 })
		v2 := f.versions(t, n)[1]
		if v2.Version != 2 || v2.SHA != p.Repo(fork).Head(branch) || v2.HubVersion == nil || *v2.HubVersion != 2 {
			t.Fatalf("the second version %+v, want version 2 at %s with hub version 2", v2, p.Repo(fork).Head(branch))
		}
		if got := len(p.RequestsTo(fakeparley.RouteUpdateChange)); got != 1 {
			t.Fatalf("%d PATCHes of the change, want 1", got)
		}
	})

	t.Run("parley without a hub version", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		p := f.parleyWorkspace(t)
		p.SetError(fakeparley.RouteChangeByCommit, http.StatusNotFound, "change not found")
		web := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		n := web.Number
		f.afImpl(t, n, agenttest.AfImpl{Files: greeting("hello"), Done: true})

		eventually(t, 30*time.Second, "the item is counted", func() bool { return len(f.versions(t, n)) == 1 })
		v := f.versions(t, n)[0]
		if v.HubVersion != nil {
			t.Fatalf("the version %+v has a hub version, want none", v)
		}
		// The hub is asked again on each of the next ticks, three times,
		// and then the version goes without one.
		change := f.item(t, n).Change
		if change == nil {
			t.Fatal("the item has no change")
		}
		want := fmt.Sprintf("change %d has no version for %s", change.Number, v.SHA[:7])
		eventually(t, 20*time.Second, "the notice "+want, func() bool { return f.hasNotice(t, n, want) })
		// The gate's pending report asks once more, and finds none.
		eventually(t, 20*time.Second, "the gate runs", func() bool { return len(f.gateExecs(n)) > 0 })
		if got := len(p.RequestsTo(fakeparley.RouteChangeByCommit)); got != 5 {
			t.Fatalf("the hub was asked %d times for the version, want 4 on the ticks and 1 by the pending report", got)
		}
		if c := len(f.noticesContaining(t, n, "has no version for")); c != 1 {
			t.Fatalf("%d notices of the missing version, want 1", c)
		}
		// Once the hub knows the version, the gate's result is reported on
		// it.
		p.SetError(fakeparley.RouteChangeByCommit, 0, "")
		f.gateQueue(t, n, agenttest.Gate{Verdict: "pass"})
		f.gated(t, n, 1)
		var reports []fakeparley.CheckReport
		eventually(t, 10*time.Second, "the gate's report", func() bool {
			reports = p.CheckReports("web")
			return len(reports) > 0
		})
		v = f.versions(t, n)[0]
		if len(reports) != 1 || reports[0].Name != gateCheck || reports[0].Status != "passed" || v.HubVersion == nil ||
			reports[0].Version != *v.HubVersion {
			t.Fatalf("the hub holds the reports %+v, want outpost-gate passed on the version %+v", reports, v)
		}
	})

	t.Run("github", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		g := f.githubWorkspace(t)
		gh := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "gh", "kind": "change", "package": "01"}))
		f.afImpl(t, gh.Number, agenttest.AfImpl{Files: greeting("hello"), Done: true})
		eventually(t, 30*time.Second, "the item is counted", func() bool { return len(f.versions(t, gh.Number)) == 1 })
		pulls := g.Pulls("acme/gh")
		if len(pulls) != 1 || pulls[0].Head != items.Branch(gh.Number) || pulls[0].Draft {
			t.Fatalf("the pull requests %+v, want one from %s marked ready", pulls, items.Branch(gh.Number))
		}
		if len(g.RequestsTo(fakegithub.RouteGraphQL)) != 1 {
			t.Fatalf("%d GraphQL requests, want 1", len(g.RequestsTo(fakegithub.RouteGraphQL)))
		}
		if v := f.versions(t, gh.Number)[0]; v.HubVersion != nil {
			t.Fatalf("the version on GitHub %+v has a hub version", v)
		}
		if c := f.item(t, gh.Number).Change; c == nil || c.Draft || c.NodeID != pulls[0].NodeID {
			t.Fatalf("the item's change %+v, want the pull request, not a draft", c)
		}

		// GitHub refusing the mutation leaves the change a draft, with a
		// notice.
		g.SetGraphQLError("the pull request is locked")
		other := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "gh", "kind": "change", "package": "01"}))
		f.afImpl(t, other.Number, agenttest.AfImpl{Files: greeting("locked"), Done: true})
		eventually(t, 30*time.Second, "the other item is counted", func() bool { return len(f.versions(t, other.Number)) == 1 })
		if c := f.item(t, other.Number).Change; c == nil || !c.Draft {
			t.Fatalf("the other item's change %+v, want a draft", c)
		}
		if !f.hasNotice(t, other.Number, "could not mark the change ready: the pull request is locked") {
			t.Fatalf("no notice of the refused mutation in %q", f.threadTexts(t, other.Number))
		}
	})
}

func TestVersions_None(t *testing.T) {
	t.Parallel()
	f := newImplementFixture(t)
	findings := []items.Finding{{ID: "G1-1", Source: "gate", Text: "the gate failed"}}
	twoTasks := map[string]*string{
		".specs/02_greeting/tasks.json":    agenttest.Text(`{"spec_id":"02","spec_name":"greeting","schema_version":3,"dependencies":[{"spec":"01","reason":"base"}],"tasks":[{"id":1,"title":"Task 1"},{"id":2,"title":"Task 2"}]}` + "\n"),
		".specs/02_greeting/progress.json": agenttest.Text(`{"spec_id":"02","spec_name":"greeting","schema_version":3,"tasks":[{"id":1,"state":"done"}]}` + "\n"),
		"greeting.txt":                     agenttest.Text("half\n"),
	}
	cases := []struct {
		name   string
		rework bool
		entry  agenttest.AfImpl
		kind   string
		reason string
	}{
		{"no push and no result", false, agenttest.AfImpl{Outcome: "no_result", Files: greeting("lost")}, "session_failed", "the implementer left no result"},
		{"no push with a result", false, agenttest.AfImpl{Outcome: "push_failed", Files: greeting("local"), Done: true}, "session_failed", "no new version on item-%d"},
		{"parked with task 2 open", false, agenttest.AfImpl{Outcome: "parked", Files: twoTasks}, "session_failed", "task 2 is not done"},
		{"the turn limit", false, agenttest.AfImpl{Outcome: "max_turns"}, "session_limit", "the implementer left no result"},
		{"a rework that failed", true, agenttest.AfImpl{Outcome: "rework_failed", Files: greeting("tried")}, "session_failed", "no new version on item-%d"},
		{"a rework with a task open", true, agenttest.AfImpl{Files: greeting("reworked"), Done: false}, "session_failed", "task 1 is not done"},
	}
	numbers := make([]int64, len(cases))
	for i, tc := range cases {
		if tc.rework {
			numbers[i] = f.reworkItem(t, findings)
		} else {
			numbers[i] = f.readyItem(t, "", "01")
		}
		f.afImpl(t, numbers[i], tc.entry)
	}
	for i, tc := range cases {
		n := numbers[i]
		reason := tc.reason
		if strings.Contains(reason, "%d") {
			reason = fmt.Sprintf(reason, n)
		}
		eventually(t, 30*time.Second, fmt.Sprintf("%s: a %s decision", tc.name, tc.kind), func() bool {
			return len(f.openDecisions(t, n, tc.kind, f.a.ID)) > 0
		})
		if got := f.openDecisions(t, n, tc.kind, f.a.ID); len(got) != 1 || got[0] != reason {
			t.Errorf("%s: %s decisions %q, want one %q", tc.name, tc.kind, got, reason)
		}
		other := "session_limit"
		if tc.kind == other {
			other = "session_failed"
		}
		if got := f.openDecisions(t, n, other, f.a.ID); len(got) != 0 {
			t.Errorf("%s: also %s decisions %q", tc.name, other, got)
		}
		want := 0
		if tc.rework {
			want = 1
		}
		if got := f.versions(t, n); len(got) != want || f.sessions(t, n, items.StepGate) != 0 {
			t.Errorf("%s: versions %+v and %d gate sessions, want %d and none", tc.name, got, f.sessions(t, n, items.StepGate), want)
		}
	}

	// Retried, an implementer starts a new implementer session, and a
	// rework runs again with the same findings file.
	retried, limited, rework := numbers[0], numbers[3], numbers[4]
	f.afImpl(t, retried, cases[0].entry, agenttest.AfImpl{Files: greeting("found"), Done: true})
	f.answerDecision(t, retried, "session_failed", "retry")
	eventually(t, 30*time.Second, "the retried implementer counts a version", func() bool { return len(f.versions(t, retried)) == 1 })
	if got := f.sessions(t, retried, items.StepImplementer); got != 2 {
		t.Fatalf("the retried item ran %d implementer sessions, want 2", got)
	}

	f.afImpl(t, limited, cases[3].entry, agenttest.AfImpl{Files: greeting("again"), Done: true})
	f.answerDecision(t, limited, "session_limit", "retry")
	eventually(t, 30*time.Second, "the implementer retried after its limit counts a version", func() bool {
		return len(f.versions(t, limited)) == 1
	})

	before, err := os.ReadFile(filepath.Join(f.home(rework), ".outpost", "findings-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.afImpl(t, rework, cases[4].entry, agenttest.AfImpl{Files: greeting("fixed"), Done: true})
	f.answerDecision(t, rework, "session_failed", "retry")
	eventually(t, 30*time.Second, "the retried rework counts a version", func() bool { return len(f.versions(t, rework)) == 2 })
	prompts := f.prompts(rework)
	if len(prompts) != 2 || prompts[0] != reworkPrompt(1) || prompts[1] != reworkPrompt(1) {
		t.Fatalf("the rework's prompts %q, want findings file 1 twice", prompts)
	}
	after, err := os.ReadFile(filepath.Join(f.home(rework), ".outpost", "findings-1.json"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("findings file 1 changed on the retry: %s, then %s (%v)", before, after, err)
	}
	var file []items.Finding
	if err := json.Unmarshal(after, &file); err != nil || len(file) != 1 || file[0] != findings[0] {
		t.Fatalf("findings file 1 is %s, want %+v", after, findings)
	}
}
