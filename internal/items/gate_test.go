package items_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// gateCheck is the name of Outpost's gate check on the hub.
const gateCheck = "outpost-gate"

// gateView is a version's gate as GET /api/v1/items/{n}/versions shows it.
type gateView struct {
	Version     int    `json:"version"`
	SHA         string `json:"sha"`
	Gate        string `json:"gate"`
	GateSummary string `json:"gate_summary"`
	Review      string `json:"review"`
}

// gates are item n's versions' gates as A reads them.
func (f *fixture) gates(t *testing.T, n int64) []gateView {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/versions", f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("versions of item %d: %d %s", n, r.Status, r.Body)
	}
	var out []gateView
	r.JSON(t, &out)
	return out
}

// gated waits until item n's version v has a gate other than pending,
// and answers it.
func (f *fixture) gated(t *testing.T, n int64, v int) gateView {
	t.Helper()
	var got gateView
	eventually(t, 45*time.Second, fmt.Sprintf("item %d's version %d is gated", n, v), func() bool {
		gs := f.gates(t, n)
		if len(gs) < v || gs[v-1].Gate == "pending" {
			return false
		}
		got = gs[v-1]
		return true
	})
	return got
}

// gateQueue writes the fake speca's gate queue in item n's HOME.
func (f *fixture) gateQueue(t *testing.T, n int64, entries ...agenttest.Gate) {
	t.Helper()
	f.script(t, n, agenttest.GateFile, entries)
}

// gateExecs are item n's speca --gate execs, in order.
func (f *fixture) gateExecs(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if len(e.Cmd) > 1 && e.Cmd[0] == "speca" && slices.Contains(e.Cmd, "--gate") {
			out = append(out, e)
		}
	}
	return out
}

// gateCheckouts are item n's execs that check a version out for its
// gate, in order.
func (f *fixture) gateCheckouts(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if len(e.Cmd) > 2 && strings.Contains(e.Cmd[2], "git worktree add") && slices.Contains(e.Cmd, "/outpost/gate") {
			out = append(out, e)
		}
	}
	return out
}

// worktreeHead is the commit checked out in the directory dir of item
// n's volume.
func (f *fixture) worktreeHead(t *testing.T, n int64, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", filepath.Join(f.volumes, items.Volume(n), dir), "rev-parse", "HEAD")
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("reading the head of %s: %v", dir, err)
	}
	return strings.TrimSpace(string(out))
}

// repeat is s repeated to n characters.
func repeat(s string, n int) string {
	return strings.Repeat(s, n/len(s)+1)[:n]
}

func TestGate_Reports(t *testing.T) {
	t.Parallel()

	t.Run("verdicts", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		long := "x" + repeat("0123456789", 2000)
		exact := repeat("abcdefghij", 2000)
		cases := []struct {
			name, status, summary string
			gate                  agenttest.Gate
		}{
			{name: "pass", status: "passed", summary: "gate passed", gate: agenttest.Gate{Verdict: "pass",
				Commands: []agenttest.GateCommand{{Name: "linter", ExitCode: agenttest.Code(0)}, {Name: "all_tests", ExitCode: agenttest.Code(0)}}}},
			{name: "fail", status: "failed", summary: "--- FAIL: TestX\nFAIL", gate: agenttest.Gate{Verdict: "fail",
				Commands: []agenttest.GateCommand{{Name: "linter", ExitCode: agenttest.Code(0), Tail: "ok"},
					{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: "--- FAIL: TestX\nFAIL"},
					{Name: "extra", ExitCode: agenttest.Code(2), Tail: "not this one"}}}},
			{name: "first failing without output", status: "failed", summary: "gate failed", gate: agenttest.Gate{Verdict: "fail",
				Commands: []agenttest.GateCommand{{Name: "linter", ExitCode: agenttest.Code(1)},
					{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: "not this one"}}}},
			{name: "not run", status: "failed", summary: "gate did not run: no test_commands", gate: agenttest.Gate{Verdict: "not_run",
				Reason: "no test_commands"}},
			{name: "timed out", status: "failed", summary: "timed out: still running TestSlow", gate: agenttest.Gate{Verdict: "fail",
				Commands: []agenttest.GateCommand{{Name: "all_tests", Tail: "still running TestSlow"}}}},
			{name: "speca failed", status: "failed", summary: "gate did not run: speca: the package does not load",
				gate: agenttest.Gate{Exit: 1, Error: "the package does not load\nat tasks.json"}},
			{name: "long", status: "failed", summary: long[1:], gate: agenttest.Gate{Verdict: "fail",
				Commands: []agenttest.GateCommand{{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: long}}}},
			{name: "exact", status: "failed", summary: exact, gate: agenttest.Gate{Verdict: "fail",
				Commands: []agenttest.GateCommand{{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: exact}}}},
		}
		numbers := make([]int64, len(cases))
		for i, tc := range cases {
			n := int64(1)
			if i > 0 {
				n = f.readyItem(t, "", "01")
			}
			numbers[i] = n
			f.gateQueue(t, n, tc.gate)
			f.afImpl(t, n, agenttest.AfImpl{Files: greeting(tc.name), Done: true})
		}
		// The first item's review objects, and its rework gives it a
		// second version.
		f.gateQueue(t, 1, cases[0].gate, cases[0].gate)
		f.reviewQueue(t, 1, object("say it again"))
		f.afImpl(t, 1, agenttest.AfImpl{Files: greeting("pass"), Done: true}, agenttest.AfImpl{Files: greeting("again")})
		for i, tc := range cases {
			n := numbers[i]
			g := f.gated(t, n, 1)
			if g.Gate != tc.status || g.GateSummary != tc.summary {
				t.Errorf("%s: the gate is %s with %q, want %s with %q", tc.name, g.Gate, g.GateSummary, tc.status, tc.summary)
			}
			if len([]rune(g.GateSummary)) > 2000 {
				t.Errorf("%s: the summary has %d characters", tc.name, len([]rune(g.GateSummary)))
			}
		}

		// The gate ran in a container of its own, at the version, with an
		// empty state directory and the gate's timeout in whole minutes.
		n := numbers[0]
		gx := f.gateExecs(n)
		if len(gx) == 0 {
			t.Fatalf("item %d ran no gate exec", n)
		}
		// The item's first agent is its implementer.
		impl := f.claudeExecs(n)
		if len(impl) == 0 || impl[0].ContainerID == gx[0].ContainerID {
			t.Fatalf("the gate ran in the implementer's container %s", gx[0].ContainerID)
		}
		e := gx[0]
		if e.Workdir != "/outpost/gate" || e.Env["XDG_STATE_HOME"] != "/outpost/gate-state" ||
			!slices.Equal(e.Cmd, []string{"speca", "02", "--gate", "full", "--timeout", "30m"}) {
			t.Fatalf("the gate ran %q in %s with XDG_STATE_HOME %q", e.Cmd, e.Workdir, e.Env["XDG_STATE_HOME"])
		}
		if gw := f.gateCheckouts(n); len(gw) == 0 || !slices.Contains(gw[0].Cmd, f.gates(t, n)[0].SHA) {
			t.Fatalf("the gate's checkout %v is not at the version %s", gw, f.gates(t, n)[0].SHA)
		}

		// A second version's gate finds the state directory empty again,
		// and the checkout recreated at its head.
		g := f.gated(t, n, 2)
		if g.Gate != "passed" || g.GateSummary != "gate passed" {
			t.Fatalf("the second version's gate is %s with %q, want passed", g.Gate, g.GateSummary)
		}
		if head := f.worktreeHead(t, n, "gate"); head != g.SHA {
			t.Fatalf("the gate's checkout is at %s, want the second version %s", head, g.SHA)
		}
	})

	t.Run("parley", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		p := f.parleyWorkspace(t)
		passing := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		failing := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		f.gateQueue(t, passing.Number, agenttest.Gate{Verdict: "pass"})
		f.gateQueue(t, failing.Number, agenttest.Gate{Verdict: "fail", Commands: []agenttest.GateCommand{{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: "it broke"}}})
		f.afImpl(t, passing.Number, agenttest.AfImpl{Files: greeting("pass"), Done: true})
		f.afImpl(t, failing.Number, agenttest.AfImpl{Files: greeting("fail"), Done: true})
		for _, tc := range []struct {
			n            int64
			status, summ string
		}{{passing.Number, "passed", "gate passed"}, {failing.Number, "failed", "it broke"}} {
			f.gated(t, tc.n, 1)
			c := f.item(t, tc.n).Change
			v := f.versions(t, tc.n)[0]
			if c == nil || v.HubVersion == nil {
				t.Fatalf("item %d has the change %+v and the version %+v", tc.n, c, v)
			}
			// The result is stored, then reported.
			var got []fakeparley.CheckReport
			eventually(t, 10*time.Second, "the gate's reports", func() bool {
				got = nil
				for _, r := range p.CheckReports("web") {
					if r.Change == c.Number && r.Name == gateCheck {
						got = append(got, r)
					}
				}
				return len(got) >= 2
			})
			want := []fakeparley.CheckReport{
				{Change: c.Number, Version: *v.HubVersion, CheckResult: fakeparley.CheckResult{Name: gateCheck, Status: "pending", Summary: got0(got).Summary}},
				{Change: c.Number, Version: *v.HubVersion, CheckResult: fakeparley.CheckResult{Name: gateCheck, Status: tc.status, Summary: tc.summ}},
			}
			if !slices.Equal(got, want) {
				t.Fatalf("item %d's gate reports %+v, want pending then %s %q on change %d version %d", tc.n, got, tc.status, tc.summ, c.Number, *v.HubVersion)
			}
		}
	})

	t.Run("github", func(t *testing.T) {
		t.Parallel()
		f := newImplementFixture(t)
		g := f.githubWorkspace(t)
		long := repeat("abcdefghij", 300)
		passing := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "gh", "kind": "change", "package": "01"}))
		failing := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "gh", "kind": "change", "package": "01"}))
		f.gateQueue(t, passing.Number, agenttest.Gate{Verdict: "pass"})
		f.gateQueue(t, failing.Number, agenttest.Gate{Verdict: "fail", Commands: []agenttest.GateCommand{{Name: "all_tests", ExitCode: agenttest.Code(1), Tail: long}}})
		f.afImpl(t, passing.Number, agenttest.AfImpl{Files: greeting("pass"), Done: true})
		f.afImpl(t, failing.Number, agenttest.AfImpl{Files: greeting("fail"), Done: true})
		for _, tc := range []struct {
			n                  int64
			state, description string
		}{{passing.Number, "success", "gate passed"}, {failing.Number, "failure", long[len(long)-fakegithub.MaxStatusDescription:]}} {
			v := f.gated(t, tc.n, 1)
			// The result is stored, then reported.
			var got []fakegithub.Status
			eventually(t, 10*time.Second, "the gate's statuses", func() bool {
				got = nil
				for _, s := range g.Statuses("acme/gh", v.SHA) {
					if s.Context == gateCheck {
						got = append(got, s)
					}
				}
				return len(got) >= 2
			})
			if len(got) != 2 || got[0].State != "pending" || got[1].State != tc.state || got[1].Description != tc.description {
				t.Fatalf("item %d's gate statuses %+v, want pending then %s %q", tc.n, got, tc.state, tc.description)
			}
		}

		// GitHub refuses a field it does not take, and a description over
		// 140 characters.
		sha := f.gates(t, passing.Number)[0].SHA
		for _, body := range []map[string]string{
			{"state": "success", "context": gateCheck, "summary": "gate passed"},
			{"state": "passed", "context": gateCheck},
			{"state": "success", "context": gateCheck, "description": repeat("d", 141)},
		} {
			data, _ := json.Marshal(body)
			req, _ := http.NewRequest(http.MethodPost, g.URL()+"/repos/acme/gh/statuses/"+sha, bytes.NewReader(data))
			req.Header.Set("Authorization", "Bearer "+g.Token())
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("GitHub answered %d to %v, want 422", res.StatusCode, body)
			}
		}
	})
}

// got0 is the first report of rs, none when rs is empty.
func got0(rs []fakeparley.CheckReport) fakeparley.CheckReport {
	if len(rs) == 0 {
		return fakeparley.CheckReport{}
	}
	return rs[0]
}

// answerWith answers item n's open decision of the kind as A with the
// option and the comment.
func (f *fixture) answerWith(t *testing.T, n int64, kind, option, comment string) {
	t.Helper()
	var id string
	if err := f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_asks WHERE type = 'decision' AND kind = ?
		AND item_ref = ? AND state = 'open'`, kind, strconv.FormatInt(n, 10)).Scan(&id); err != nil {
		t.Fatalf("no open %s decision of item %d: %v", kind, n, err)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", f.a.Key,
		map[string]any{"option": option, "comment": comment}); r.Status != http.StatusOK {
		t.Fatalf("answering %s: %d %s", option, r.Status, r.Body)
	}
}

// blockedDecision waits for item n's open blocked decision to A, checks
// its options, and answers its body.
func (f *fixture) blockedDecision(t *testing.T, n int64) string {
	t.Helper()
	var body, options string
	eventually(t, 30*time.Second, fmt.Sprintf("item %d's blocked decision", n), func() bool {
		return f.DB().SqlDB.QueryRow(`SELECT body, options FROM outpost_asks WHERE type = 'decision' AND kind = 'blocked'
			AND item_ref = ? AND state = 'open' AND to_id = ?`, strconv.FormatInt(n, 10), f.a.ID).Scan(&body, &options) == nil
	})
	var opts []string
	if err := json.Unmarshal([]byte(options), &opts); err != nil || !slices.Equal(opts, []string{"revise", "abandon", "take_over"}) {
		t.Fatalf("the blocked decision's options are %s, want revise, abandon, take_over", options)
	}
	return body
}

// reworkFindings is the findings file k of item n's rework, decoded
// once it is written whole.
func (f *fixture) reworkFindings(t *testing.T, n int64, k int) []map[string]any {
	t.Helper()
	path := filepath.Join(f.home(n), ".outpost", fmt.Sprintf("findings-%d.json", k))
	var out []map[string]any
	eventually(t, 30*time.Second, "the findings file "+path, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && json.Unmarshal(data, &out) == nil
	})
	return out
}

func TestGate_Blocked(t *testing.T) {
	t.Parallel()
	f := newImplementFixture(t)
	key := map[string]*string{"secrets/key.txt": agenttest.Text("k\n")}
	f.afImpl(t, 1, agenttest.AfImpl{Files: key, Done: true},
		agenttest.AfImpl{Files: map[string]*string{"secrets/key.txt": nil, "greeting.txt": agenttest.Text("hi\n")}})
	f.gateQueue(t, 1, agenttest.Gate{Verdict: "pass"})
	docs := f.readyItem(t, "", "01")
	f.afImpl(t, docs, agenttest.AfImpl{Files: map[string]*string{"docs/a.md": agenttest.Text("a\n")}, Done: true})
	f.gateQueue(t, docs, agenttest.Gate{Verdict: "pass"})
	abandoned := f.readyItem(t, "", "01")
	f.afImpl(t, abandoned, agenttest.AfImpl{Files: key, Done: true})
	taken := f.readyItem(t, "", "01")
	f.afImpl(t, taken, agenttest.AfImpl{Files: key, Done: true})
	unchanged := f.readyItem(t, "", "01")
	f.afImpl(t, unchanged, agenttest.AfImpl{Files: key, Done: true}, agenttest.AfImpl{Outcome: "nothing_changed"})

	body := f.blockedDecision(t, 1)
	if !strings.Contains(body, "secrets/key.txt") || !strings.Contains(body, "secrets/**") {
		t.Fatalf("the blocked decision's body %q names neither secrets/key.txt nor secrets/**", body)
	}
	if !strings.Contains(body, "secrets/key.txt: secrets/**") {
		t.Fatalf("the blocked decision's body %q does not give the path with its rule", body)
	}
	if v := f.gates(t, 1); len(v) != 1 || v[0].Gate != "blocked" || v[0].Review != "skipped" {
		t.Fatalf("item 1's versions %+v, want one with the gate blocked and the review skipped", v)
	}
	if len(f.gateExecs(1)) != 0 || len(f.claudeExecs(1)) != 1 || f.sessions(t, 1, items.StepGate) != 0 {
		t.Fatalf("item 1 ran %d gate execs, %d agents and %d gate sessions, want none past the implementer",
			len(f.gateExecs(1)), len(f.claudeExecs(1)), f.sessions(t, 1, items.StepGate))
	}

	// revise reworks the item with the comment as a person's finding.
	f.answerWith(t, 1, "blocked", "revise", "drop the key")
	got := f.reworkFindings(t, 1, 1)
	if want := []map[string]any{{"id": "P1", "source": "person", "text": "drop the key"}}; len(got) != 1 ||
		got[0]["id"] != want[0]["id"] || got[0]["source"] != want[0]["source"] || got[0]["text"] != want[0]["text"] {
		t.Fatalf("the rework's findings %v, want %v", got, want)
	}
	if g := f.gated(t, 1, 2); g.Gate != "passed" {
		t.Fatalf("item 1's second version's gate is %s, want passed", g.Gate)
	}

	// A version touching a path that only asks an approver is gated.
	if g := f.gated(t, docs, 1); g.Gate != "passed" {
		t.Fatalf("item %d's gate is %s, want passed", docs, g.Gate)
	}

	f.blockedDecision(t, abandoned)
	f.answerDecision(t, abandoned, "blocked", "abandon")
	eventually(t, 20*time.Second, "the item is abandoned", func() bool { return f.item(t, abandoned).State == items.StateAbandoned })

	f.blockedDecision(t, taken)
	f.answerDecision(t, taken, "blocked", "take_over")
	eventually(t, 20*time.Second, "the item is taken over", func() bool { return f.item(t, taken).Hold == "taken_over" })
	branch := items.Branch(taken)
	if notes := f.noticesContaining(t, taken, "taken over by a: push to "+branch+" on "); len(notes) != 1 {
		t.Fatalf("no notice of the take-over naming %s and its remote in %q", branch, f.threadTexts(t, taken))
	}

	// revise without a comment gives a finding of its own, and a rework
	// that changes nothing leaves the version blocked.
	f.blockedDecision(t, unchanged)
	f.answerWith(t, unchanged, "blocked", "revise", "")
	got = f.reworkFindings(t, unchanged, 1)
	if len(got) != 1 || got[0]["text"] != "The owner asked for a revision without a comment." || got[0]["source"] != "person" {
		t.Fatalf("the rework's findings %v, want the owner's revision without a comment", got)
	}
	eventually(t, 30*time.Second, "the rework fails", func() bool {
		return len(f.openDecisions(t, unchanged, "session_failed", f.a.ID)) == 1
	})
	if got := f.openDecisions(t, unchanged, "session_failed", f.a.ID)[0]; got != "the rework changed nothing and the version is still blocked" {
		t.Fatalf("the rework failed with %q", got)
	}
	if len(f.gateExecs(unchanged)) != 0 || f.sessions(t, unchanged, items.StepGate) != 0 || f.sessions(t, unchanged, items.StepCodeReview) != 0 {
		t.Fatalf("item %d was gated or reviewed after its blocked version", unchanged)
	}

	// On Parley a blocked version, which has a change version, reports
	// no check.
	p := f.parleyWorkspace(t)
	f.protect(t, "web", map[string]any{"glob": "secrets/**", "block": true})
	web := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
	f.afImpl(t, web.Number, agenttest.AfImpl{Files: key, Done: true})
	f.blockedDecision(t, web.Number)
	if v := f.versions(t, web.Number); len(v) != 1 || v[0].HubVersion == nil {
		t.Fatalf("item %d's versions %+v, want one with a change version", web.Number, v)
	}
	time.Sleep(300 * time.Millisecond)
	if r := p.CheckReports("web"); len(r) != 0 {
		t.Fatalf("the hub holds the check reports %+v for a blocked version, want none", r)
	}
}
