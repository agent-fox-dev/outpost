package delegation_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// offerOfWork is the id of the latest offer of the task or item n.
func (f *fixture) offerOfWork(t *testing.T, kind string, n int64) string {
	t.Helper()
	return f.text(t, `SELECT id FROM outpost_offers WHERE kind = ? AND ref = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, kind, n)
}

// hasNotice reports whether task n's transcript holds the notice.
func (f *fixture) hasNotice(t *testing.T, n int64, text string) bool {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.kind = 'notice' AND json_extract(e.data, '$.text') = ?`, n, text) == 1
}

// taskFor creates, as m, a claude-code task on w for the member.
func (f *fixture) taskFor(t *testing.T, m member, prompt, to string) int64 {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", m.Key, map[string]any{
		"workspace": "w", "agent": "claude-code", "model": "sonnet", "prompt": prompt, "for": to,
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task for %s: %d %s", to, r.Status, r.Body)
	}
	var v struct {
		Number int64  `json:"number"`
		State  string `json:"state"`
		Owner  string `json:"owner"`
	}
	r.JSON(t, &v)
	if v.State != "offered" || v.Owner != m.ID {
		t.Fatalf("the task for %s is %s owned by %s, want offered and owned by %s", to, v.State, v.Owner, m.Name)
	}
	return v.Number
}

// itemFor creates, as m, an item on s for the member.
func (f *fixture) itemFor(t *testing.T, m member, title string, plan bool, to string) int64 {
	t.Helper()
	return f.createItem(t, m, map[string]any{"workspace": "s", "kind": "change", "title": title, "text": "x", "plan": plan, "for": to})
}

func TestAssign_Waits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.taskFor(t, f.a, "hi", "b")
	for range 5 {
		if _, err := f.s.Tasks().Admit(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.text(t, `SELECT state FROM outpost_tasks WHERE number = ?`, n); got != "offered" || len(f.execsOf(n)) != 0 {
		t.Fatalf("after five admissions task %d is %s with %d execs, want offered and none", n, got, len(f.execsOf(n)))
	}
	wantError(t, f.s.Do(t, http.MethodPost, path("tasks", n, "messages"), f.a.Key, map[string]any{"text": "go"}),
		http.StatusConflict, "task is offered")
	wantError(t, f.s.Do(t, http.MethodPost, path("tasks", n, "resume"), f.a.Key, nil), http.StatusConflict, "task is offered")

	f.answer(t, f.b, f.requestOf(t, f.offerOfWork(t, "task", n)), "yes")
	f.waitTask(t, n, "idle")
	if got := f.ownerOf(t, "tasks", n); got != "b" {
		t.Fatalf("task %d is owned by %s after b's yes, want b", n, got)
	}
	if got := f.text(t, `SELECT account_id FROM outpost_tasks WHERE number = ?`, n); got != f.b.Account {
		t.Fatalf("task %d runs on account %s, want b's %s", n, got, f.b.Account)
	}
	if got, _ := f.s.Tasks().Credential(context.Background(), n, "ANTHROPIC_API_KEY"); got != servertest.AccountCredential("b-key") {
		t.Fatalf("task %d's session holds the credential %q, want b's", n, got)
	}
	if len(f.agentExecs(n)) == 0 {
		t.Fatalf("task %d's agent never ran its prompt", n)
	}

	// An item for b plans once b accepts; one with plan false stays new.
	planned := f.itemFor(t, f.a, "Planned", true, "b")
	unplanned := f.itemFor(t, f.a, "Unplanned", false, "b")
	for _, i := range []int64{planned, unplanned} {
		if got := f.text(t, `SELECT state FROM outpost_items WHERE number = ?`, i); got != "new" {
			t.Fatalf("item %d for b is %s, want new", i, got)
		}
	}
	wantError(t, f.s.Do(t, http.MethodPost, path("items", planned, "plan"), f.a.Key, nil), http.StatusConflict, "item is offered")
	f.answer(t, f.b, f.requestOf(t, f.offerOfWork(t, "item", planned)), "yes")
	f.answer(t, f.b, f.requestOf(t, f.offerOfWork(t, "item", unplanned)), "yes")
	if got := f.text(t, `SELECT state FROM outpost_items WHERE number = ?`, planned); got == "new" {
		t.Fatalf("item %d did not plan after b's yes", planned)
	}
	if got := f.text(t, `SELECT state FROM outpost_items WHERE number = ?`, unplanned); got != "new" || f.ownerOf(t, "items", unplanned) != "b" {
		t.Fatalf("item %d with plan false is %s owned by %s after b's yes, want new and b", unplanned, got, f.ownerOf(t, "items", unplanned))
	}

	// For oneself, nothing is made.
	tasks, itemCount := f.count(t, `SELECT COUNT(*) FROM outpost_tasks`), f.count(t, `SELECT COUNT(*) FROM outpost_items`)
	wantError(t, f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.a.Key, map[string]any{
		"workspace": "w", "agent": "claude-code", "model": "sonnet", "prompt": "hi", "for": "a",
	}), http.StatusBadRequest, "cannot offer to yourself")
	wantError(t, f.s.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{
		"workspace": "s", "kind": "change", "title": "Mine", "text": "x", "for": "a",
	}), http.StatusBadRequest, "cannot offer to yourself")
	if f.count(t, `SELECT COUNT(*) FROM outpost_tasks`) != tasks || f.count(t, `SELECT COUNT(*) FROM outpost_items`) != itemCount {
		t.Fatal("work for oneself was stored")
	}

	// The creator needs no account: C has none.
	f.taskFor(t, f.c, "for b", "b")
}

func TestAssign_Declined(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	declined := f.taskFor(t, f.a, "hi", "b")
	f.answer(t, f.b, f.requestOf(t, f.offerOfWork(t, "task", declined)), "no")
	if got := f.text(t, `SELECT state FROM outpost_tasks WHERE number = ?`, declined); got != "archived" ||
		!f.hasNotice(t, declined, "declined by b") || len(f.execsOf(declined)) != 0 {
		t.Fatalf("declined task %d is %s with %d execs, want archived with the notice, never started", declined, got, len(f.execsOf(declined)))
	}
	item := f.itemFor(t, f.a, "Declined", true, "b")
	f.answer(t, f.b, f.requestOf(t, f.offerOfWork(t, "item", item)), "no")
	if got := f.text(t, `SELECT state FROM outpost_items WHERE number = ?`, item); got != "new" || f.ownerOf(t, "items", item) != "a" {
		t.Fatalf("declined item %d is %s owned by %s, want new and a", item, got, f.ownerOf(t, "items", item))
	}
	if r := f.s.Do(t, http.MethodPost, path("items", item, "plan"), f.a.Key, nil); r.Status != http.StatusAccepted {
		t.Fatalf("planning the declined item: %d %s", r.Status, r.Body)
	}

	// A withdrawn offer of work for b: the task archived, the item new.
	withdrawn := f.taskFor(t, f.a, "hi", "b")
	if r := f.s.Do(t, http.MethodPost, path("offers", f.offerOfWork(t, "task", withdrawn), "withdraw"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("withdrawing: %d %s", r.Status, r.Body)
	}
	if got := f.text(t, `SELECT state FROM outpost_tasks WHERE number = ?`, withdrawn); got != "archived" || !f.hasNotice(t, withdrawn, "offer withdrawn by a") {
		t.Fatalf("task %d is %s after the withdrawal, want archived with the notice", withdrawn, got)
	}
	item = f.itemFor(t, f.a, "Withdrawn", false, "b")
	if r := f.s.Do(t, http.MethodPost, path("offers", f.offerOfWork(t, "item", item), "withdraw"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("withdrawing: %d %s", r.Status, r.Body)
	}
	if got := f.text(t, `SELECT state FROM outpost_items WHERE number = ?`, item); got != "new" || f.ownerOf(t, "items", item) != "a" {
		t.Fatalf("item %d is %s owned by %s after the withdrawal, want new and a", item, got, f.ownerOf(t, "items", item))
	}
}
