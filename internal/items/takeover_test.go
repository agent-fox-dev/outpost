package items_test

import (
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// takeOverAnswer is POST /api/v1/items/{n}/takeover's answer.
type takeOverAnswer struct {
	Branch string `json:"branch"`
	Remote string `json:"remote"`
}

// takeOver takes item n over as A, failing the test unless it is taken.
func (f *fixture) takeOver(t *testing.T, n int64) takeOverAnswer {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/takeover", f.a.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("taking item %d over: %d %s", n, r.Status, r.Body)
	}
	var out takeOverAnswer
	r.JSON(t, &out)
	return out
}

// giveBack gives item n back as A.
func (f *fixture) giveBack(t *testing.T, n int64) {
	t.Helper()
	if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/give-back", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("giving item %d back: %d %s", n, r.Status, r.Body)
	}
}

// running waits until a session of item n runs.
func (f *fixture) running(t *testing.T, n int64) {
	t.Helper()
	eventually(t, 30*time.Second, "a session of item "+strconv.FormatInt(n, 10)+" runs", func() bool { return f.item(t, n).Running })
}

// stopped checks that item n's session stopped without a decision.
func (f *fixture) stopped(t *testing.T, n int64) {
	t.Helper()
	eventually(t, 30*time.Second, "item "+strconv.FormatInt(n, 10)+"'s session stops", func() bool { return !f.item(t, n).Running })
	time.Sleep(300 * time.Millisecond)
	if c := f.decisionsOf(t, n, "session_failed"); c != 0 {
		t.Fatalf("item %d's stopped session raised %d session_failed decisions", n, c)
	}
}

// doneTasks is item n's package with its task done, as a person pushes it.
func doneTasks(text string) map[string]string {
	files := specPackage(".specs", "02", "greeting", "active", []string{"01"}, "done")
	files["greeting.txt"] = text + "\n"
	return files
}

// sleeping is an implementer entry that works long enough to be taken over.
var sleeping = agenttest.AfImpl{Files: greeting("slow"), Done: true, Sleep: 20}

func TestItem_TakeOverAndGiveBack(t *testing.T) {
	t.Parallel()

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		f := newReviewFixture(t)
		// A pushed head with every task done is the next version.
		f.afImpl(t, 1, sleeping)
		f.gateQueue(t, 1, passing)
		// Without a push the implementer starts again.
		unpushed := f.readyItem(t, "", "01")
		f.afImpl(t, unpushed, sleeping, agenttest.AfImpl{Files: greeting("again"), Done: true})
		// A pushed head leaving a task pending is no version.
		pending := f.readyItem(t, "", "01")
		f.afImpl(t, pending, sleeping, agenttest.AfImpl{Files: greeting("again"), Done: true})
		// An unchanged head with every task done has its version gated and
		// reviewed again.
		unchanged := f.readyItem(t, "", "01")
		f.gateQueue(t, unchanged, passing, passing)
		f.reviewQueue(t, unchanged, object("say it again"), agree)
		f.afImpl(t, unchanged, agenttest.AfImpl{Files: greeting("hello"), Done: true}, sleeping)

		f.running(t, 1)
		got := f.takeOver(t, 1)
		want := f.workspaceRepoURL(t, "w")
		if u, err := url.Parse(want); err == nil && u.User != nil {
			u.User = nil
			want = u.String()
		}
		if got.Branch != "item-1" || got.Remote != want {
			t.Fatalf("the take-over answered %+v, want item-1 on %s", got, want)
		}
		if it := f.item(t, 1); it.Hold != "taken_over" {
			t.Fatalf("item 1's hold is %q, want taken_over", it.Hold)
		}
		f.stopped(t, 1)
		f.repoW.Commit(t, "item-1", doneTasks("by hand"), "finish by hand")
		f.giveBack(t, 1)
		if it := f.item(t, 1); it.Hold != "" {
			t.Fatalf("item 1's hold is %q after the give-back", it.Hold)
		}
		found := false
		for _, e := range f.itemEvents(t, f.a.ID, items.EventTypeState, 1) {
			found = found || e["event"] == "give_back"
		}
		if !found {
			t.Fatalf("no item.state event of the give-back: %v", f.itemEvents(t, f.a.ID, items.EventTypeState, 1))
		}
		g := f.gated(t, 1, 1)
		if g.SHA != f.repoW.Head("item-1") || g.Gate != "passed" {
			t.Fatalf("item 1's version %+v, want the pushed head %s gated", g, f.repoW.Head("item-1"))
		}
		if c := f.sessions(t, 1, items.StepImplementer); c != 1 {
			t.Fatalf("item 1 ran %d implementer sessions, want 1", c)
		}

		f.running(t, unpushed)
		f.takeOver(t, unpushed)
		f.stopped(t, unpushed)
		f.giveBack(t, unpushed)
		eventually(t, 30*time.Second, "the implementer starts again", func() bool { return f.sessions(t, unpushed, items.StepImplementer) == 2 })

		f.running(t, pending)
		f.takeOver(t, pending)
		f.stopped(t, pending)
		f.repoW.Commit(t, items.Branch(pending), map[string]string{"greeting.txt": "half\n"}, "half done")
		f.giveBack(t, pending)
		eventually(t, 30*time.Second, "the implementer starts again", func() bool { return f.sessions(t, pending, items.StepImplementer) == 2 })
		if v := f.versions(t, pending); len(v) != 0 {
			t.Fatalf("item %d has the versions %+v, want none", pending, v)
		}

		eventually(t, 60*time.Second, "the rework runs", func() bool {
			return f.sessions(t, unchanged, items.StepRework) == 1 && f.item(t, unchanged).Running
		})
		f.takeOver(t, unchanged)
		f.stopped(t, unchanged)
		f.giveBack(t, unchanged)
		f.landed(t, unchanged)
		if v := f.reviews(t, unchanged); len(v) != 1 || v[0].Gate != "passed" || v[0].Review != "passed" {
			t.Fatalf("item %d's versions %+v, want version 1 gated and reviewed again", unchanged, v)
		}
		if g, r := len(f.gateExecs(unchanged)), len(f.versionReviews(unchanged)); g != 2 || r != 2 {
			t.Fatalf("item %d's version was gated %d and reviewed %d times, want twice each", unchanged, g, r)
		}
		if c := f.sessions(t, unchanged, items.StepImplementer) + f.sessions(t, unchanged, items.StepRework); c != 2 {
			t.Fatalf("item %d ran %d implementer and rework sessions, want 2", unchanged, c)
		}
	})

	t.Run("refusals and decisions", func(t *testing.T) {
		t.Parallel()
		f := newReviewFixture(t)
		f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = 1`)
		r := f.Do(t, http.MethodPost, "/api/v1/items/1/takeover", f.a.Key, nil)
		if r.Status != http.StatusConflict || !strings.Contains(string(r.Body), "item is done") {
			t.Fatalf("taking a done item over: %d %s, want 409 item is done", r.Status, r.Body)
		}

		// A decision answered take_over stops the running session the
		// same way.
		blocked := f.readyItem(t, "", "01")
		f.afImpl(t, blocked, agenttest.AfImpl{Files: map[string]*string{"secrets/key.txt": agenttest.Text("k\n")}, Done: true})
		f.blockedDecision(t, blocked)
		// A gate is made to run while the decision is open: its fake waits
		// for an entry that never comes.
		f.exec(t, `UPDATE outpost_item_versions SET gate = 'pending' WHERE item_number = ?`, blocked)
		f.exec(t, `UPDATE outpost_items SET step_due = 'gate' WHERE number = ?`, blocked)
		f.running(t, blocked)
		f.answerDecision(t, blocked, "blocked", "take_over")
		eventually(t, 20*time.Second, "the item is taken over", func() bool { return f.item(t, blocked).Hold == "taken_over" })
		f.stopped(t, blocked)

		// Give-back on a planning item runs the planning give-back.
		planning := f.readyItem(t, "", "01")
		f.exec(t, `UPDATE outpost_items SET state = 'planning', package_number = '' WHERE number = ?`, planning)
		f.takeOver(t, planning)
		f.giveBack(t, planning)
		eventually(t, 30*time.Second, "the planning give-back runs", func() bool { return f.sessions(t, planning, items.StepGivenBack) == 1 })
		if c := f.sessions(t, planning, items.StepImplementer); c != 0 {
			t.Fatalf("the planning item ran %d implementer sessions", c)
		}

		// A ready item given back starts its implementer.
		ready := f.readyItem(t, "taken_over", "01")
		f.afImpl(t, ready, sleeping)
		f.giveBack(t, ready)
		eventually(t, 30*time.Second, "the implementer starts", func() bool { return len(f.prompts(ready)) > 0 })
		if it := f.item(t, ready); it.State != items.StateImplementing || it.Hold != "" {
			t.Fatalf("item %d given back ready is %s held %q, want implementing", ready, it.State, it.Hold)
		}

		// A take-over cancels the item's open decisions; given back
		// unchanged, its blocked version asks once again.
		again := f.readyItem(t, "", "01")
		f.afImpl(t, again, agenttest.AfImpl{Files: map[string]*string{"secrets/key.txt": agenttest.Text("k\n")}, Done: true})
		f.blockedDecision(t, again)
		f.takeOver(t, again)
		openBlocked := func() int {
			return f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'decision' AND kind = 'blocked' AND item_ref = ?
				AND state = 'open'`, strconv.FormatInt(again, 10))
		}
		if c := openBlocked(); c != 0 {
			t.Fatalf("item %d taken over keeps %d open blocked decisions", again, c)
		}
		f.giveBack(t, again)
		eventually(t, 30*time.Second, "the blocked decision is raised again", func() bool { return openBlocked() > 0 })
		time.Sleep(300 * time.Millisecond)
		if c := openBlocked(); c != 1 {
			t.Fatalf("item %d given back holds %d open blocked decisions, want 1", again, c)
		}
	})

	t.Run("parley on a newer default branch", func(t *testing.T) {
		t.Parallel()
		f := newReviewFixture(t)
		p := f.parleyWorkspace(t)
		f.protect(t, "web", map[string]any{"glob": "secrets/**", "block": true})
		web := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		n := web.Number
		f.afImpl(t, n, sleeping)
		f.gateQueue(t, n, passing)
		f.reviewQueue(t, n, agree)
		eventually(t, 30*time.Second, "the implementer runs", func() bool { return len(f.prompts(n)) > 0 })
		f.takeOver(t, n)
		// The default branch moves on with a blocked path, and the person
		// moves the item's branch onto it before pushing their work.
		upstream := p.Repo("web")
		upstream.Commit(t, gitrepo.DefaultBranch, map[string]string{"secrets/upstream.txt": "u\n"}, "add a secret upstream")
		fork := p.Repo("web--i" + strconv.FormatInt(n, 10))
		branch := items.Branch(n)
		cmd := exec.Command("git", "-C", fork.Dir, "fetch", "--quiet", upstream.Dir, "+refs/heads/"+gitrepo.DefaultBranch+":refs/heads/"+branch)
		cmd.Env = gitrepo.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("moving %s onto the new default branch: %v\n%s", branch, err, out)
		}
		fork.Commit(t, branch, map[string]string{"greeting.txt": "hello\n"}, "greet")
		f.giveBack(t, n)
		if g := f.gated(t, n, 1); g.Gate != "passed" {
			t.Fatalf("item %d's version is %s, want passed: only greeting.txt left the default branch", n, g.Gate)
		}
	})

	t.Run("parley", func(t *testing.T) {
		t.Parallel()
		f := newReviewFixture(t)
		f.parleyWorkspace(t)
		web := created(t, f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "web", "kind": "change", "package": "01"}))
		f.afImpl(t, web.Number, sleeping)
		// The fork is made when the first session checks the branch out,
		// before the implementer starts.
		eventually(t, 30*time.Second, "the implementer runs", func() bool { return len(f.prompts(web.Number)) > 0 })
		got := f.takeOver(t, web.Number)
		fork := f.item(t, web.Number).ForkURL
		u, err := url.Parse(fork)
		if err != nil || fork == "" {
			t.Fatalf("the item's fork URL %q", fork)
		}
		u.User = nil
		if got.Remote != u.String() || strings.Contains(got.Remote, "@") || !strings.Contains(got.Remote, "web--i"+strconv.FormatInt(web.Number, 10)) {
			t.Fatalf("the take-over's remote %q, want the fork %s without credentials", got.Remote, u.String())
		}
	})
}
