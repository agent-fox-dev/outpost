package tasks_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// githubWorkspace registers the workspace name over the repository
// acme/<name> of the GitHub API g, whose main's protection requires
// Outpost's checks, and returns the repository.
func (f *fixture) githubWorkspace(t *testing.T, g *fakegithub.Hub, name string) *gitrepo.Repo {
	t.Helper()
	full := "acme/" + name
	repo := g.AddRepo(t, full)
	g.SetProtection(full, "main", &fakegithub.Protection{Contexts: []string{"outpost-gate", "outpost-review", "outpost-release"}})
	f.register(t, map[string]any{
		"name": name, "hub": "github", "repo": full, "hub_url": g.URL(), "credential": g.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": imageOf(name),
	})
	return repo
}

// ciWait is a CI wait as the API answers it.
type ciWait struct {
	ID        int64  `json:"id"`
	Ref       string `json:"ref"`
	SHA       string `json:"sha"`
	State     string `json:"state"`
	StartedAt string `json:"started_at"`
}

// waitFor posts a CI wait of task n for the ref with the member's key.
func (f *fixture) waitFor(t *testing.T, n int64, ref string) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, taskPath(n, "ci-waits"), f.memberKey, map[string]any{"ref": ref})
}

// waiting posts the CI wait and answers it, failing the test on anything
// but 201.
func (f *fixture) waiting(t *testing.T, n int64, ref string) ciWait {
	t.Helper()
	r := f.waitFor(t, n, ref)
	if r.Status != http.StatusCreated {
		t.Fatalf("waiting for CI of %s: status %d: %s", ref, r.Status, r.Body)
	}
	var w ciWait
	r.JSON(t, &w)
	return w
}

// storedWaits reads task n's CI waits from the database, by id.
func (f *fixture) storedWaits(t *testing.T, n int64) []ciWait {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT id, ref, sha, state, started_at FROM outpost_ci_waits WHERE task_number = ? ORDER BY id`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []ciWait
	for rows.Next() {
		var w ciWait
		if err := rows.Scan(&w.ID, &w.Ref, &w.SHA, &w.State, &w.StartedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	return out
}

// countWaits counts the stored CI waits.
func (f *fixture) countWaits(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_ci_waits`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pollCI runs the CI poll once.
func (f *fixture) pollCI(t *testing.T) {
	t.Helper()
	if err := f.s.Tasks().RunCIPoll(f.runCtx()); err != nil {
		t.Fatalf("polling CI: %v", err)
	}
}

// ciTurns are the CI messages the fake agent received for task n.
func (f *fixture) ciTurns(t *testing.T, n int64) []string {
	t.Helper()
	var out []string
	for _, m := range texts(f.received(t, n)) {
		if strings.HasPrefix(m, "CI for ") || strings.HasPrefix(m, "No CI result for ") {
			out = append(out, m)
		}
	}
	return out
}

func TestCIWait_Start(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	g := fakegithub.New(t)
	repo := f.githubWorkspace(t, g, "gh")
	n := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref := fmt.Sprintf("outpost/%d", n)
	sha := repo.Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")

	r := f.waitFor(t, n, ref)
	if r.Status != http.StatusCreated {
		t.Fatalf("waiting: status %d: %s", r.Status, r.Body)
	}
	var fields map[string]any
	r.JSON(t, &fields)
	if got := sortedKeys(fields); !slices.Equal(got, []string{"id", "ref", "sha", "started_at", "state"}) {
		t.Fatalf("a CI wait has the fields %v", got)
	}
	var w ciWait
	r.JSON(t, &w)
	if w.Ref != ref || w.SHA != sha || w.State != "waiting" || !at(t, w.StartedAt).Equal(clock.Now()) {
		t.Fatalf("the wait is %+v, want %s at %s waiting since %v", w, ref, sha, clock.Now())
	}
	res := f.callTool(t, f.sessionToken(t, n), "wait_for_ci", map[string]any{"number": n, "ref": ref})
	var mw ciWait
	if res.IsError || json.Unmarshal([]byte(res.Text), &mw) != nil || mw.Ref != ref || mw.SHA != sha || mw.State != "waiting" {
		t.Fatalf("wait_for_ci answered %+v", res)
	}

	before := f.countWaits(t)
	for _, scripted := range []int{0, http.StatusNotFound} {
		if scripted != 0 {
			g.SetError(fakegithub.RouteCommit, scripted, "Not Found")
		}
		r := f.waitFor(t, n, "nope")
		if r.Status != http.StatusBadRequest || r.ErrorMessage() != "ref nope not found" {
			t.Fatalf("an unknown ref (hub answering %d): status %d %q, want 400 ref nope not found", scripted, r.Status, r.ErrorMessage())
		}
	}
	g.SetError(fakegithub.RouteCommit, 0, "")
	if f.countWaits(t) != before {
		t.Fatal("a refused wait was stored")
	}

	// On Parley the ref is read in the task's fork.
	p := fakeparley.New(t)
	f.parleyWorkspace(t, p, "pw", nil)
	m := f.create(t, f.memberKey, taskBody("pw", "hello", nil)).Number
	f.waitState(t, m, "idle")
	if r := f.waitFor(t, m, "nope"); r.Status != http.StatusBadRequest || r.ErrorMessage() != "ref nope not found" {
		t.Fatalf("an unknown ref on Parley: status %d %q", r.Status, r.ErrorMessage())
	}
	pref := fmt.Sprintf("outpost/%d", m)
	psha := p.Repo(fmt.Sprintf("pw--t%d", m)).Commit(t, pref, map[string]string{"work.txt": "1"}, "Work")
	if pw := f.waiting(t, m, pref); pw.SHA != psha || pw.State != "waiting" {
		t.Fatalf("the wait on Parley is %+v, want the fork's head %s", pw, psha)
	}
}

// ciCase is a CI result a hub reports for a wait, and what the wait comes
// to.
type ciCase struct {
	name   string
	runs   []fakegithub.CheckRun    // GitHub's check runs
	checks []fakeparley.CheckResult // Parley's change checks
	state  string                   // the wait's state after the poll
	lines  []string                 // the message's check lines
}

// doneRun is a completed check run with its conclusion.
func doneRun(name, conclusion string) fakegithub.CheckRun {
	return fakegithub.CheckRun{Name: name, Status: "completed", Conclusion: conclusion}
}

func TestCIWait_Result(t *testing.T) {
	t.Parallel()
	many := []fakegithub.CheckRun{}
	for i := 1; i <= 30; i++ {
		many = append(many, doneRun(fmt.Sprintf("job-%02d", i), "success"))
	}
	many = append(many, doneRun("job-31", "failure"))
	manyLines := []string{}
	for _, r := range many {
		manyLines = append(manyLines, r.Name+": "+r.Conclusion)
	}
	github := []ciCase{
		{name: "all success", runs: []fakegithub.CheckRun{doneRun("test", "success"), doneRun("lint", "success")},
			state: "passed", lines: []string{"lint: success", "test: success"}},
		{name: "one failure", runs: []fakegithub.CheckRun{doneRun("test", "failure"), doneRun("lint", "success")},
			state: "failed", lines: []string{"lint: success", "test: failure"}},
		{name: "one cancelled", runs: []fakegithub.CheckRun{doneRun("test", "cancelled"), doneRun("lint", "success")},
			state: "failed", lines: []string{"lint: success", "test: cancelled"}},
		{name: "neutral and skipped with a success", runs: []fakegithub.CheckRun{doneRun("a", "neutral"), doneRun("b", "skipped"), doneRun("c", "success")},
			state: "passed", lines: []string{"a: neutral", "b: skipped", "c: success"}},
		{name: "neutral and skipped alone", runs: []fakegithub.CheckRun{doneRun("a", "neutral"), doneRun("b", "skipped")},
			state: "failed", lines: []string{"a: neutral", "b: skipped"}},
		{name: "31 runs over two pages", runs: many, state: "failed", lines: manyLines},
	}
	for _, tc := range github {
		t.Run("github "+tc.name, func(t *testing.T) {
			t.Parallel()
			ciResultOnGitHub(t, tc)
		})
	}
	t.Run("github on an awake task", func(t *testing.T) {
		t.Parallel()
		ciResultOnAnAwakeTask(t)
	})

	parley := []ciCase{
		{name: "all passed", checks: []fakeparley.CheckResult{{Name: "test", Status: "passed"}, {Name: "lint", Status: "passed"}},
			state: "passed", lines: []string{"lint: passed", "test: passed"}},
		{name: "one failed", checks: []fakeparley.CheckResult{{Name: "test", Status: "failed"}, {Name: "lint", Status: "passed"}},
			state: "failed", lines: []string{"lint: passed", "test: failed"}},
		{name: "one pending", checks: []fakeparley.CheckResult{{Name: "test", Status: "pending"}, {Name: "lint", Status: "passed"}},
			state: "waiting"},
	}
	for _, tc := range parley {
		t.Run("parley "+tc.name, func(t *testing.T) {
			t.Parallel()
			ciResultOnParley(t, tc)
		})
	}
}

// ciResultOnGitHub has an asleep task wait for its branch on GitHub, first
// with a run in progress and then with the case's runs, and checks what
// the woken agent receives.
func ciResultOnGitHub(t *testing.T, tc ciCase) {
	f, clock := newClockFixture(t)
	g := fakegithub.New(t)
	repo := f.githubWorkspace(t, g, "gh")
	n := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref := fmt.Sprintf("outpost/%d", n)
	sha := repo.Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")
	w := f.waiting(t, n, ref)
	f.putToSleep(t, clock, n)

	// A run still in progress keeps the wait waiting.
	g.SetCheckRuns("acme/gh", sha, []fakegithub.CheckRun{{Name: "test", Status: "in_progress"}})
	clock.Advance(time.Minute)
	f.pollCI(t)
	if got := f.storedWaits(t, n)[0].State; got != "waiting" {
		t.Fatalf("with a run in progress the wait is %s, want waiting", got)
	}
	f.wantState(t, n, "asleep", "while CI runs")

	g.SetCheckRuns("acme/gh", sha, tc.runs)
	clock.Advance(time.Minute)
	f.pollCI(t)
	want := f.wantCIResult(t, n, ref, sha, tc)
	if got := f.storedWaits(t, n)[0]; got.ID != w.ID {
		t.Fatalf("the wait is %+v, want wait %d", got, w.ID)
	}
	if indexOf(f.storedEvents(t, n), "notice", "woken by a CI result") < 0 {
		t.Fatalf("no notice %q", "woken by a CI result")
	}
	if u := userEvent(t, f.storedEvents(t, n), want); u.Author == nil || *u.Author != "outpost" {
		t.Fatalf("the CI message is by %v, want outpost", u.Author)
	}
}

// ciResultOnAnAwakeTask checks that a result reaches an idle task as a
// turn, without waking it.
func ciResultOnAnAwakeTask(t *testing.T) {
	f, clock := newClockFixture(t)
	g := fakegithub.New(t)
	repo := f.githubWorkspace(t, g, "gh")
	n := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref := fmt.Sprintf("outpost/%d", n)
	sha := repo.Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")
	f.waiting(t, n, ref)
	g.SetCheckRuns("acme/gh", sha, []fakegithub.CheckRun{doneRun("test", "success")})
	clock.Advance(time.Minute)
	f.pollCI(t)
	eventually(t, "the CI result as a turn", func() bool { return len(f.ciTurns(t, n)) == 1 && f.state(t, n) == "idle" })
	if indexOf(f.storedEvents(t, n), "notice", "woken by a CI result") >= 0 {
		t.Fatal("an awake task was woken")
	}
}

// ciResultOnParley has an asleep task wait for its branch in its Parley
// fork, whose change's second version carries the case's checks.
func ciResultOnParley(t *testing.T, tc ciCase) {
	f, clock := newClockFixture(t)
	p := fakeparley.New(t)
	f.parleyWorkspace(t, p, "pw", nil)
	n := f.create(t, f.memberKey, taskBody("pw", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref, fork := fmt.Sprintf("outpost/%d", n), fmt.Sprintf("pw--t%d", n)
	sha := p.Repo(fork).Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")
	f.waiting(t, n, ref)
	f.putToSleep(t, clock, n)
	// The change's first version had another head; its checks are
	// those of the version at the waited commit.
	p.AddChange("pw", fakeparley.Change{Number: 3, State: "open", SourceWorkspace: fork, SourceBranch: ref, Version: 2, HeadSHA: sha})
	p.SetChangeChecks("pw", 3, 1, []fakeparley.CheckResult{{Name: "test", Status: "failed"}})
	p.SetChangeChecks("pw", 3, 2, tc.checks)
	clock.Advance(time.Minute)
	f.pollCI(t)
	if tc.state == "waiting" {
		time.Sleep(200 * time.Millisecond)
		if got := f.storedWaits(t, n)[0].State; got != "waiting" {
			t.Fatalf("with a check pending the wait is %s", got)
		}
		f.wantState(t, n, "asleep", "while a check is pending")
		return
	}
	f.wantCIResult(t, n, ref, sha, tc)
}

// wantCIResult waits for task n's agent to receive the case's CI message
// for the ref at sha, as its one CI turn, and for the wait to end in the
// case's state; it answers the message.
func (f *fixture) wantCIResult(t *testing.T, n int64, ref, sha string, tc ciCase) string {
	t.Helper()
	want := "CI for " + ref + " at " + sha[:7] + ": " + tc.state + "\n" + strings.Join(tc.lines, "\n")
	eventually(t, "the CI result delivered", func() bool { return len(f.ciTurns(t, n)) == 1 && f.state(t, n) == "idle" })
	if got := f.ciTurns(t, n); got[0] != want {
		t.Fatalf("the agent received %q, want %q", got[0], want)
	}
	if got := f.storedWaits(t, n)[0].State; got != tc.state {
		t.Fatalf("the wait is %s, want %s", got, tc.state)
	}
	return want
}

func TestCIWait_TimeoutWhileTheHubFails(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	g := fakegithub.New(t)
	repo := f.githubWorkspace(t, g, "gh")
	n := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref := fmt.Sprintf("outpost/%d", n)
	sha := repo.Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")
	start := clock.Now()
	f.waiting(t, n, ref)

	// The hub answers, with an error, from here on.
	g.SetError(fakegithub.RouteCommit, http.StatusUnauthorized, "Bad credentials")
	g.SetError(fakegithub.RouteCheckRuns, http.StatusUnauthorized, "Bad credentials")
	clock.Set(start.Add(30 * time.Minute))
	_ = f.s.Tasks().RunCIPoll(f.runCtx())
	if got := f.storedWaits(t, n)[0].State; got != "waiting" {
		t.Fatalf("30 minutes in the wait is %s, want waiting", got)
	}
	clock.Set(start.Add(60 * time.Minute))
	_ = f.s.Tasks().RunCIPoll(f.runCtx())
	want := "No CI result for " + ref + " at " + sha[:7] + " after 60 minutes"
	eventually(t, "the timeout delivered", func() bool { return len(f.ciTurns(t, n)) == 1 && f.state(t, n) == "idle" })
	if got := f.ciTurns(t, n); got[0] != want {
		t.Fatalf("the agent received %q, want %q", got[0], want)
	}
	if got := f.storedWaits(t, n)[0].State; got != "timed_out" {
		t.Fatalf("the wait is %s, want timed_out", got)
	}
}

func TestCIWait_Timeout(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	g := fakegithub.New(t)
	repo := f.githubWorkspace(t, g, "gh")
	n := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref := fmt.Sprintf("outpost/%d", n)
	sha := repo.Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")
	start := clock.Now()
	f.waiting(t, n, ref)

	clock.Set(start.Add(59 * time.Minute))
	f.pollCI(t)
	if got := f.storedWaits(t, n)[0].State; got != "waiting" {
		t.Fatalf("59 minutes in the wait is %s, want waiting", got)
	}
	clock.Set(start.Add(60 * time.Minute))
	f.pollCI(t)
	want := "No CI result for " + ref + " at " + sha[:7] + " after 60 minutes"
	eventually(t, "the timeout delivered", func() bool { return len(f.ciTurns(t, n)) == 1 && f.state(t, n) == "idle" })
	if got := f.ciTurns(t, n); got[0] != want {
		t.Fatalf("the agent received %q, want %q", got[0], want)
	}
	if got := f.storedWaits(t, n)[0].State; got != "timed_out" {
		t.Fatalf("the wait is %s, want timed_out", got)
	}
	clock.Set(start.Add(61 * time.Minute))
	f.pollCI(t)
	time.Sleep(200 * time.Millisecond)
	if got := f.ciTurns(t, n); len(got) != 1 {
		t.Fatalf("the timeout was delivered %d times", len(got))
	}
}

func TestCIWait_NewerPush(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	g := fakegithub.New(t)
	repo := f.githubWorkspace(t, g, "gh")
	n := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	f.waitState(t, n, "idle")
	ref := fmt.Sprintf("outpost/%d", n)
	sha1 := repo.Commit(t, ref, map[string]string{"work.txt": "1"}, "Work")
	start := clock.Now()
	first := f.waiting(t, n, ref)

	clock.Set(start.Add(30 * time.Minute))
	sha2 := repo.Commit(t, ref, map[string]string{"work.txt": "2"}, "More work")
	clock.Set(start.Add(31 * time.Minute))
	f.pollCI(t)
	waits := f.storedWaits(t, n)
	if len(waits) != 2 || waits[0].ID != first.ID || waits[0].State != "replaced" ||
		waits[1].SHA != sha2 || waits[1].State != "waiting" || !at(t, waits[1].StartedAt).Equal(start.Add(31*time.Minute)) {
		t.Fatalf("the waits after the push are %+v, want the first replaced and one on %s since %v", waits, sha2, start.Add(31*time.Minute))
	}
	notice := "a newer push replaced the wait for " + sha1[:7]
	if indexOf(f.storedEvents(t, n), "notice", notice) < 0 {
		t.Fatalf("no notice %q: %v", notice, noticesOf(f.storedEvents(t, n)))
	}

	// The old commit's result is never delivered.
	g.SetCheckRuns("acme/gh", sha1, []fakegithub.CheckRun{{Name: "test", Status: "completed", Conclusion: "success"}})
	clock.Set(start.Add(90 * time.Minute))
	f.pollCI(t)
	time.Sleep(200 * time.Millisecond)
	if got := f.ciTurns(t, n); len(got) != 0 {
		t.Fatalf("the replaced commit's result was delivered: %q", got)
	}
	if got := f.storedWaits(t, n)[1].State; got != "waiting" {
		t.Fatalf("59 minutes after the push the wait is %s, want waiting", got)
	}
	clock.Set(start.Add(91 * time.Minute))
	f.pollCI(t)
	eventually(t, "the timeout of the new wait", func() bool { return len(f.ciTurns(t, n)) == 1 && f.state(t, n) == "idle" })
	if got := f.ciTurns(t, n)[0]; got != "No CI result for "+ref+" at "+sha2[:7]+" after 60 minutes" {
		t.Fatalf("the agent received %q", got)
	}
}

func TestCIWait_NoCI(t *testing.T) {
	t.Parallel()
	f, _ := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	gitTask := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	p := fakeparley.New(t)
	f.parleyWorkspace(t, p, "pw", nil)
	parleyTask := f.create(t, f.memberKey, taskBody("pw", "hello", nil)).Number
	g := fakegithub.New(t)
	f.githubWorkspace(t, g, "gh")
	githubTask := f.create(t, f.memberKey, taskBody("gh", "hello", nil)).Number
	for _, n := range []int64{gitTask, parleyTask, githubTask} {
		f.waitState(t, n, "idle")
	}

	refuse := func(n int64, ref string, status int, want string, prefix bool) {
		t.Helper()
		before := f.countWaits(t)
		r := f.waitFor(t, n, ref)
		msg := r.ErrorMessage()
		ok := msg == want
		if prefix {
			ok = strings.HasPrefix(msg, want)
		}
		if r.Status != status || !ok {
			t.Fatalf("waiting on task %d for %q: status %d %q, want %d %q", n, ref, r.Status, msg, status, want)
		}
		if f.countWaits(t) != before {
			t.Fatalf("the refused wait on task %d was stored", n)
		}
	}
	refuse(gitTask, "main", http.StatusConflict, "capability ci unavailable: plain Git reports no CI", false)
	refuse(gitTask, "", http.StatusBadRequest, "ref is required", false)
	refuse(parleyTask, "", http.StatusBadRequest, "ref is required", false)
	p.Stop()
	refuse(parleyTask, "main", http.StatusServiceUnavailable, "hub "+p.URL()+" unreachable: ", true)
	g.Stop()
	refuse(githubTask, "main", http.StatusServiceUnavailable, "hub "+g.URL()+" unreachable: ", true)
}
