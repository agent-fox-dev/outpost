package delegation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/delegation"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// spawned is a spawn's answer.
type spawned struct {
	Kind   string `json:"kind"`
	Number int64  `json:"number"`
	Parent struct {
		Kind   string `json:"kind"`
		Number int64  `json:"number"`
	} `json:"parent"`
	Owner struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"owner"`
	BaseSHA string `json:"base_sha"`
}

// results counts the results in task n's transcript.
func (f *fixture) results(t *testing.T, n int64) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.kind = 'result'`, n)
}

// say sends the text to task n as m and waits for the turn's result and
// the task idle.
func (f *fixture) say(t *testing.T, m member, n int64, text string) {
	t.Helper()
	before := f.results(t, n)
	if r := f.s.Do(t, http.MethodPost, path("tasks", n, "messages"), m.Key, map[string]any{"text": text}); r.Status/100 != 2 {
		t.Fatalf("%s's message to task %d: %d %s", m.Name, n, r.Status, r.Body)
	}
	eventually(t, fmt.Sprintf("task %d's turn", n), func() bool { return f.results(t, n) > before })
	f.waitTask(t, n, "idle")
}

// push has task n's agent commit the file and push its branch.
func (f *fixture) push(t *testing.T, m member, n int64, file string) {
	t.Helper()
	f.say(t, m, n, fmt.Sprintf("tool echo %s > %s.go && git add %s.go && git commit -q -m %s && git push -q origin HEAD:outpost/%d",
		file, file, file, file, n))
}

// spawn posts the spawn of a child of task n with task n's session token.
func (f *fixture) spawn(t *testing.T, n int64, body map[string]any) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, path("tasks", n, "spawn"), f.sessionToken(t, n), body)
}

// spawnedOK posts the spawn and answers the child, failing on anything
// but 201.
func (f *fixture) spawnedOK(t *testing.T, n int64, body map[string]any) spawned {
	t.Helper()
	r := f.spawn(t, n, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("spawning from task %d: %d %s", n, r.Status, r.Body)
	}
	var v spawned
	r.JSON(t, &v)
	return v
}

// lastMCP is the last MCP call of task n's agent.
func (f *fixture) lastMCP(t *testing.T, n int64) agenttest.MCPCall {
	t.Helper()
	rec, err := agenttest.ReadRecord(filepath.Join(f.eng.VolumeDir(tasks.ContainerName(n)), "home"))
	if err != nil {
		t.Fatal(err)
	}
	for i := len(rec.Runs) - 1; i >= 0; i-- {
		if calls := rec.Runs[i].MCP; len(calls) > 0 {
			return calls[len(calls)-1]
		}
	}
	t.Fatalf("task %d's agent made no MCP call", n)
	return agenttest.MCPCall{}
}

// isAncestor reports whether commit a is an ancestor of commit b in the
// repository.
func isAncestor(t *testing.T, repo *gitrepo.Repo, a, b string) bool {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", repo.Dir, "merge-base", "--is-ancestor", a, b)
	cmd.Env = gitrepo.Env()
	return cmd.Run() == nil
}

// setBranch points the repository's branch at the commit.
func setBranch(t *testing.T, repo *gitrepo.Repo, branch, sha string) {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", repo.Dir, "update-ref", "refs/heads/"+branch, sha)
	cmd.Env = gitrepo.Env()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("moving %s: %v: %s", branch, err, out)
	}
}

// outpostTurns counts the turns of task n by outpost holding the text.
func (f *fixture) outpostTurns(t *testing.T, n int64, text string) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.kind = 'user' AND e.author = ? AND json_extract(e.data, '$.text') = ?`, n, tasks.AuthorOutpost, text)
}

func TestSpawn_Child(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// The refusals of the body come after the caller and before the
	// pushed commit: task 2 has pushed nothing yet.
	wantError(t, f.spawn(t, f.task2, map[string]any{"brief": "x", "agent": "x"}), http.StatusBadRequest, "unknown agent x")
	wantError(t, f.spawn(t, f.task2, map[string]any{"brief": "x", "model": strings.Repeat("m", 129)}),
		http.StatusBadRequest, "model must be 1 to 128 characters")
	wantError(t, f.spawn(t, f.task2, map[string]any{"brief": "x", "workspace": "nope"}), http.StatusNotFound, "workspace not found")
	f.exec(t, `UPDATE outpost_workspaces SET items_allowed = 0, items_reason = 'no items here' WHERE name = 's'`)
	wantError(t, f.spawn(t, f.task2, map[string]any{"brief": "x"}), http.StatusConflict, "no items here")
	f.exec(t, `UPDATE outpost_workspaces SET items_allowed = 1, items_reason = '' WHERE name = 's'`)

	// Task 1's agent pushes h1 and spawns through MCP: a task.
	f.push(t, f.a, f.task1, "h1")
	h1 := f.repo.Head("outpost/1")
	f.say(t, f.a, f.task1, `mcp spawn_task {"number":1,"brief":"do y"}`)
	call := f.lastMCP(t, f.task1)
	var envelope struct {
		Result struct {
			IsError           bool    `json:"isError"`
			StructuredContent spawned `json:"structuredContent"`
		} `json:"result"`
	}
	if call.Error != "" || json.Unmarshal([]byte(call.Answer), &envelope) != nil || envelope.Result.IsError {
		t.Fatalf("spawn_task answered %q %q", call.Answer, call.Error)
	}
	v := envelope.Result.StructuredContent
	if v.Kind != "task" || v.Number != 3 || v.Parent.Kind != "task" || v.Parent.Number != 1 || v.Owner.Username != "a" || v.BaseSHA != h1 {
		t.Fatalf("spawn_task answered %+v, want task 3 of task 1, owned by a, from %s", v, h1)
	}
	f.waitTask(t, 3, "idle")
	if got := f.repo.Head("outpost/3"); got != h1 {
		t.Fatalf("outpost/3 is at %s, want h1 %s", got, h1)
	}
	row := f.text(t, `SELECT base_branch || ' ' || agent || ' ' || model || ' ' || mode || ' ' || prompt || ' ' ||
		parent_kind || ' ' || parent || ' ' || base_sha FROM outpost_tasks WHERE number = 3`)
	if want := "main claude-code sonnet auto do y task 1 " + h1; row != want {
		t.Fatalf("task 3 is %q, want %q", row, want)
	}
	got := f.auditOf(t, "task.spawn")
	if len(got) != 1 || got[0].actorID != f.a.ID || got[0].subjectKind != "task" || got[0].subjectID != "3" ||
		!strings.Contains(got[0].details, `"parent":{"kind":"task","number":1}`) {
		t.Fatalf("audit holds %+v, want task.spawn of task 3 from task 1 by a", got)
	}

	// Task 2, on s with a spec root, spawns an item from its pushed head.
	f.push(t, f.a, f.task2, "h2")
	h2 := f.repo.Head("outpost/2")
	iv := f.spawnedOK(t, f.task2, map[string]any{"brief": "do y"})
	if iv.Kind != "item" || iv.Number != 2 || iv.Parent.Number != 2 || iv.BaseSHA != h2 {
		t.Fatalf("task 2's spawn answered %+v, want item 2 from %s", iv, h2)
	}
	if row := f.text(t, `SELECT kind || ' ' || title || ' ' || state || ' ' || parent_kind FROM outpost_items WHERE number = 2`); row != "change do y planning task" {
		t.Fatalf("item 2 is %q, want a change titled do y, planning, of a task", row)
	}
	eventually(t, "item-2 from h2", func() bool {
		head := f.repo.Head("item-2")
		return head != "" && isAncestor(t, f.repo, h2, head)
	})
	blank := f.spawnedOK(t, f.task2, map[string]any{"brief": "\n  \n" + strings.Repeat("é", 250) + "\nsecond"})
	if title := f.text(t, `SELECT title FROM outpost_items WHERE number = ?`, blank.Number); title != strings.Repeat("é", 200) {
		t.Fatalf("the item of a brief starting with blank lines is titled %q", title)
	}

	// Handed to b, task 1 spawns children owned by b.
	o := f.offered(t, f.a, "tasks", f.task1, "b")
	f.answer(t, f.b, f.requestOf(t, o.ID), "yes")
	if v := f.spawnedOK(t, f.task1, map[string]any{"brief": "for b"}); v.Owner.Username != "b" {
		t.Fatalf("the spawn after the hand-over is owned by %s, want b", v.Owner.Username)
	}

	// On Parley the child's fork gets the parent's pushed head.
	pn := f.createTask(t, f.a, map[string]any{"workspace": "pw", "prompt": "say 1", "mode": "auto"})
	f.waitTask(t, pn, "idle")
	// The agent pushes to its fork with the hub's credential, which a
	// real session's egress proxy adds.
	fork := fmt.Sprintf("pw--t%d", pn)
	withToken := strings.Replace(f.p.GitURL(fork), "http://", "http://x:"+f.p.Token()+"@", 1)
	f.say(t, f.a, pn, fmt.Sprintf("tool echo hp > hp.go && git add hp.go && git commit -q -m hp && git push -q %s HEAD:outpost/%d", withToken, pn))
	hp := f.p.Repo(fork).Head(fmt.Sprintf("outpost/%d", pn))
	if hp == "" {
		t.Fatalf("task %d pushed nothing to its fork", pn)
	}
	pv := f.spawnedOK(t, pn, map[string]any{"brief": "on parley"})
	if pv.Kind != "task" || pv.BaseSHA != hp {
		t.Fatalf("the Parley spawn answered %+v, want a task from %s", pv, hp)
	}
	f.waitTask(t, pv.Number, "idle")
	if got := f.p.Repo(fmt.Sprintf("pw--t%d", pv.Number)).Head(fmt.Sprintf("outpost/%d", pv.Number)); got != hp {
		t.Fatalf("the child's fork has outpost/%d at %s, want %s", pv.Number, got, hp)
	}
}

func TestSpawn_Rejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	counts := func() string {
		return fmt.Sprintf("%d tasks, %d items", f.count(t, `SELECT COUNT(*) FROM outpost_tasks`), f.count(t, `SELECT COUNT(*) FROM outpost_items`))
	}
	before := counts()
	asPerson := func(body map[string]any) *servertest.Response {
		return f.s.Do(t, http.MethodPost, path("tasks", f.task1, "spawn"), f.a.Key, body)
	}

	// The order: brief, caller, pushed commit.
	wantError(t, asPerson(map[string]any{"brief": ""}), http.StatusBadRequest, "brief must be 1 to 100000 bytes")
	wantError(t, asPerson(map[string]any{"brief": "x"}), http.StatusForbidden, "only a session may spawn")
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": "x", "agent": "codex"}), http.StatusConflict, "push a starting commit first")

	// A pushed head that origin's main has reached is no starting commit:
	// the check fetches origin's main, which the container has not seen.
	f.push(t, f.a, f.task1, "h1")
	setBranch(t, f.repo, "main", f.repo.Head("outpost/1"))
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": "x"}), http.StatusConflict, "push a starting commit first")
	f.push(t, f.a, f.task1, "h2")

	// The repository before the mode, the mode before the limit.
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": "x", "workspace": "v", "agent": "codex"}),
		http.StatusConflict, "the starting commit is not in workspace v")
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": "x", "agent": "codex"}),
		http.StatusConflict, "codex runs only in full; the parent is auto")
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": "x", "workspace": "s"}),
		http.StatusConflict, "a work item runs in full mode; the parent is auto")
	for _, brief := range []string{"", strings.Repeat("x", 100001), strings.Repeat("é", 50001)} {
		wantError(t, f.spawn(t, f.task1, map[string]any{"brief": brief}), http.StatusBadRequest, "brief must be 1 to 100000 bytes")
	}
	wantError(t, f.s.Do(t, http.MethodPost, path("tasks", f.task2, "spawn"), f.sessionToken(t, f.task1), map[string]any{"brief": "x"}),
		http.StatusForbidden, fmt.Sprintf("this token is limited to task %d", f.task1))
	if got := counts(); got != before {
		t.Fatalf("after the refusals: %s, want %s", got, before)
	}

	// A brief of 100000 bytes is taken; its child may not spawn.
	child := f.spawnedOK(t, f.task1, map[string]any{"brief": strings.Repeat("x", 100000)})
	f.waitTask(t, child.Number, "idle")
	before = counts()
	wantError(t, f.spawn(t, child.Number, map[string]any{"brief": "x"}), http.StatusForbidden, "a spawned task cannot spawn")
	if got := counts(); got != before {
		t.Fatalf("after the child's spawn: %s, want %s", got, before)
	}
}

// modeRule is the reference of a spawned child's mode: the parent's rule
// first, then the child's own.
func modeRule(parent, agentName, kind, asked string) (string, int, string) {
	if parent == tasks.ModeAuto {
		switch {
		case kind == "item":
			return "", http.StatusConflict, "a work item runs in full mode; the parent is auto"
		case agentName == "codex":
			return "", http.StatusConflict, "codex runs only in full; the parent is auto"
		}
		return tasks.ModeAuto, 0, ""
	}
	switch {
	case kind == "item" && asked == tasks.ModeAuto:
		return "", http.StatusBadRequest, "items run in full mode"
	case kind == "item":
		return tasks.ModeFull, 0, ""
	case agentName == "codex" && asked == tasks.ModeAuto:
		return "", http.StatusBadRequest, tasks.MsgCodexAuto
	case asked != "":
		return asked, 0, ""
	case agentName == "codex":
		return tasks.ModeFull, 0, ""
	}
	return tasks.ModeAuto, 0, ""
}

func TestSpawn_Mode(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		parent := rapid.SampledFrom([]string{tasks.ModeAuto, tasks.ModeFull}).Draw(rt, "parent")
		agentName := rapid.SampledFrom([]string{"claude-code", "codex"}).Draw(rt, "agent")
		kind := rapid.SampledFrom([]string{"task", "item"}).Draw(rt, "kind")
		asked := rapid.SampledFrom([]string{"", tasks.ModeAuto, tasks.ModeFull}).Draw(rt, "asked")
		want, status, msg := modeRule(parent, agentName, kind, asked)
		got, err := delegation.ChildMode(parent, agentName, kind, asked)
		var he *echo.HTTPError
		switch {
		case status == 0 && (err != nil || got != want):
			rt.Fatalf("mode %q (%v), want %q", got, err, want)
		case status != 0 && (!errors.As(err, &he) || he.Code != status || he.Message != msg):
			rt.Fatalf("answered %q, %v; want %d %q", got, err, status, msg)
		}
	})
}

func TestSpawn_ResultOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, servertest.WithOptions(func(o *server.Options) { o.ItemTick = -1 }))
	f.push(t, f.a, f.task1, "h1")
	child := f.spawnedOK(t, f.task1, map[string]any{"brief": "do y"})
	const result = "Result of task 3: echo: do y"
	eventually(t, "task 1's turn of the result", func() bool { return f.outpostTurns(t, f.task1, result) == 1 })
	f.waitTask(t, child.Number, "idle")
	f.say(t, f.a, child.Number, "again")
	f.waitTask(t, f.task1, "idle")
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.author = ? AND json_extract(e.data, '$.text') LIKE 'Result of task 3:%'`, f.task1, tasks.AuthorOutpost); got != 1 {
		t.Fatalf("task 1 received %d results of task 3, want 1", got)
	}

	// Items: a ready child once, through done; an abandoned one.
	f.push(t, f.a, f.task2, "h2")
	ready := f.spawnedOK(t, f.task2, map[string]any{"brief": "ready one"})
	abandoned := f.spawnedOK(t, f.task2, map[string]any{"brief": "abandoned one"})
	ctx := tasks.WithRunner(context.Background(), f.s.Tasks())
	move := func(n int64, event string) {
		t.Helper()
		tx, err := f.s.DB().SqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := items.Move(ctx, tx, n, event); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	move(ready.Number, items.EventApproved)
	readyText := fmt.Sprintf("Result of item %d: ready", ready.Number)
	eventually(t, "task 2's turn of the ready item", func() bool { return f.outpostTurns(t, f.task2, readyText) == 1 })
	f.exec(t, `UPDATE outpost_items SET state = 'publishing' WHERE number = ?`, ready.Number)
	move(ready.Number, items.EventPublished)
	if r := f.s.Do(t, http.MethodPost, path("items", abandoned.Number, "abandon"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandoning: %d %s", r.Status, r.Body)
	}
	abandonedText := fmt.Sprintf("Result of item %d: abandoned", abandoned.Number)
	eventually(t, "task 2's turn of the abandoned item", func() bool { return f.outpostTurns(t, f.task2, abandonedText) == 1 })
	f.waitTask(t, f.task2, "idle")
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.author = ? AND json_extract(e.data, '$.text') LIKE ?`,
		f.task2, tasks.AuthorOutpost, fmt.Sprintf("Result of item %d:%%", ready.Number)); got != 1 {
		t.Fatalf("task 2 received %d results of item %d, want 1", got, ready.Number)
	}
}

func TestSpawn_Limit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, servertest.WithOptions(func(o *server.Options) { o.SpawnsPerDay = 3 }))
	f.push(t, f.a, f.task1, "h1")
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": ""}), http.StatusBadRequest, "brief must be 1 to 100000 bytes")
	for i := range 3 {
		f.spawnedOK(t, f.task1, map[string]any{"brief": fmt.Sprintf("child %d", i)})
	}
	tasksBefore, itemsBefore := f.count(t, `SELECT COUNT(*) FROM outpost_tasks`), f.count(t, `SELECT COUNT(*) FROM outpost_items`)
	now := f.clock.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	wantError(t, f.spawn(t, f.task1, map[string]any{"brief": "one too many"}), http.StatusTooManyRequests,
		"spawn limit reached; resets at "+midnight.Format(time.RFC3339))
	if f.count(t, `SELECT COUNT(*) FROM outpost_tasks`) != tasksBefore || f.count(t, `SELECT COUNT(*) FROM outpost_items`) != itemsBefore {
		t.Fatal("the refused spawn created work")
	}
	f.clock.Set(midnight.Add(time.Minute))
	f.spawnedOK(t, f.task1, map[string]any{"brief": "the next day"})
}

func TestSpawn_DefaultLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.push(t, f.a, f.task1, "h1")
	// 49 spawns of the day are counted already.
	f.exec(t, `INSERT INTO outpost_spawn_counts (team, day, count) VALUES (?, ?, 49)`,
		f.s.TeamID(), f.clock.Now().UTC().Format(time.DateOnly))
	f.spawnedOK(t, f.task1, map[string]any{"brief": "the 50th"})
	if r := f.spawn(t, f.task1, map[string]any{"brief": "the 51st"}); r.Status != http.StatusTooManyRequests {
		t.Fatalf("the 51st spawn: %d %s", r.Status, r.Body)
	}
}
