package delegation_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// handActions are the actions that change who holds work or may reach it.
var handActions = map[string]bool{
	"task.access": true, "task.grant": true, "task.ungrant": true,
	"offer.create": true, "offer.accept": true, "offer.decline": true, "offer.withdraw": true,
	"task.reassign": true, "item.reassign": true, "task.takeover": true, "item.takeover": true,
	"task.resume": true, "item.give_back": true, "task.spawn": true, "decision.answer": true,
}

// logged is an audit entry as GET /team/audit answers it, or as a test
// expects one.
type logged struct {
	ID     int64  `json:"id"`
	Action string `json:"action"`
	Actor  struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"actor"`
	Subject struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"subject"`
	Details map[string]any `json:"details"`
}

// entry is the entry of the action by the member on the subject with the
// details, compared as JSON.
func entry(action string, by member, kind, id string, details map[string]any) logged {
	e := logged{Action: action}
	e.Actor.Kind, e.Actor.ID = "member", by.ID
	e.Subject.Kind, e.Subject.ID = kind, id
	b, _ := json.Marshal(details)
	_ = json.Unmarshal(b, &e.Details)
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	return e
}

// lastAudit is the id of the newest audit entry, 0 for none.
func (f *fixture) lastAudit(t *testing.T) int64 {
	t.Helper()
	n, err := strconv.ParseInt(f.text(t, `SELECT COALESCE(MAX(id), 0) FROM outpost_audit`), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// handsSince are the entries of the hand actions after the id, as GET
// /team/audit answers them, oldest first.
func (f *fixture) handsSince(t *testing.T, after int64) []logged {
	t.Helper()
	var out []logged
	before := ""
	for {
		r := f.s.Do(t, http.MethodGet, "/api/v1/team/audit?limit=500"+before, f.admin.Key, nil)
		if r.Status != http.StatusOK {
			t.Fatalf("reading the audit log: %d %s", r.Status, r.Body)
		}
		var page struct {
			Entries    []logged `json:"entries"`
			NextBefore *int64   `json:"next_before"`
		}
		r.JSON(t, &page)
		done := page.NextBefore == nil
		for _, e := range page.Entries {
			if e.ID <= after {
				done = true
				break
			}
			if handActions[e.Action] {
				if e.Details == nil {
					e.Details = map[string]any{}
				}
				out = append(out, e)
			}
		}
		if done {
			break
		}
		before = fmt.Sprintf("&before=%d", *page.NextBefore)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// sameEntries reports how got differs from want, ignoring ids, "" for no
// difference.
func sameEntries(got, want []logged) string {
	if len(got) != len(want) {
		return fmt.Sprintf("%d entries, want %d:\n got %+v\nwant %+v", len(got), len(want), got, want)
	}
	for i := range got {
		g := got[i]
		g.ID = 0
		if !reflect.DeepEqual(g, want[i]) {
			return fmt.Sprintf("entry %d is %+v, want %+v", i, g, want[i])
		}
	}
	return ""
}

// do sends the request as m and fails unless it answers status.
func (f *fixture) do(t *testing.T, m member, method, p string, body any, status int) *servertest.Response {
	t.Helper()
	r := f.s.Do(t, method, p, m.Key, body)
	if r.Status != status {
		t.Fatalf("%s %s as %s: %d %s, want %d", method, p, m.Name, r.Status, r.Body, status)
	}
	return r
}

func TestAudit_Actions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n, item := f.task1, f.item1
	task, itemID := strconv.FormatInt(n, 10), strconv.FormatInt(item, 10)
	rapid.Check(t, func(rt *rapid.T) {
		from := f.lastAudit(t)
		var want []logged
		offered := func(kind string, ref int64) offerView {
			o := f.offered(t, f.a, kind, ref, f.b.Name)
			want = append(want, entry("offer.create", f.a, "offer", o.ID, map[string]any{"kind": o.Kind, "ref": ref, "to": f.b.ID}))
			return o
		}
		steps := rapid.IntRange(1, 5).Draw(rt, "steps")
		for range steps {
			switch rapid.SampledFrom([]string{"access", "grant", "ungrant", "bad grant", "offer and withdraw",
				"offer and decline", "offer to self", "item offer and withdraw", "item offer to nobody"}).Draw(rt, "action") {
			case "access":
				general := rapid.SampledFrom([]string{"private", "team_watch", "team_drive"}).Draw(rt, "general")
				f.do(t, f.a, http.MethodPut, path("tasks", n, "access"), map[string]any{"general": general}, http.StatusOK)
				want = append(want, entry("task.access", f.a, "task", task, map[string]any{"general": general}))
			case "grant":
				role := rapid.SampledFrom([]string{"watcher", "driver"}).Draw(rt, "role")
				f.do(t, f.a, http.MethodPut, path("tasks", n, "grants", f.b.Name), map[string]any{"role": role}, http.StatusOK)
				want = append(want, entry("task.grant", f.a, "task", task, map[string]any{"user": f.b.ID, "role": role}))
			case "ungrant":
				f.do(t, f.a, http.MethodDelete, path("tasks", n, "grants", f.b.Name), nil, http.StatusNoContent)
				want = append(want, entry("task.ungrant", f.a, "task", task, map[string]any{"user": f.b.ID}))
			case "bad grant":
				f.do(t, f.a, http.MethodPut, path("tasks", n, "grants", f.b.Name), map[string]any{"role": "owner"}, http.StatusBadRequest)
			case "offer and withdraw":
				o := offered("tasks", n)
				f.do(t, f.a, http.MethodPost, path("offers", o.ID, "withdraw"), nil, http.StatusOK)
				want = append(want, entry("offer.withdraw", f.a, "offer", o.ID, map[string]any{"kind": "task", "ref": n, "to": f.b.ID}))
			case "offer and decline":
				o := offered("tasks", n)
				f.answer(t, f.b, f.requestOf(t, o.ID), "no")
				want = append(want, entry("offer.decline", f.b, "offer", o.ID, map[string]any{"kind": "task", "ref": n, "to": f.b.ID}))
			case "offer to self":
				if r := f.offer(t, f.a, "tasks", n, f.a.Name); r.Status/100 != 4 {
					t.Fatalf("offering task %d to its owner: %d %s", n, r.Status, r.Body)
				}
			case "item offer and withdraw":
				o := offered("items", item)
				f.do(t, f.a, http.MethodPost, path("offers", o.ID, "withdraw"), nil, http.StatusOK)
				want = append(want, entry("offer.withdraw", f.a, "offer", o.ID, map[string]any{"kind": "item", "ref": item, "to": f.b.ID}))
			case "item offer to nobody":
				if r := f.offer(t, f.a, "items", item, "nobody"); r.Status/100 != 4 {
					t.Fatalf("offering item %s to nobody: %d %s", itemID, r.Status, r.Body)
				}
			}
		}
		if diff := sameEntries(f.handsSince(t, from), want); diff != "" {
			t.Fatal(diff)
		}
	})

	// An entry is kept 365 days and pruned after.
	now := f.clock.Now()
	err := events.WithTx(context.Background(), f.s.DB().SqlDB, func(tx *sql.Tx) error {
		for subject, age := range map[string]int{"kept": 365, "pruned": 366} {
			if err := audit.Record(context.Background(), tx, audit.Entry{
				At: now.Add(-time.Duration(age) * 24 * time.Hour), Actor: audit.Actor{Kind: audit.ActorMember, ID: f.a.ID},
				Action: "task.access", SubjectKind: "task", SubjectID: subject, Details: map[string]any{"general": "private"},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := audit.Prune(context.Background(), f.s.DB().SqlDB, now); err != nil {
		t.Fatal(err)
	}
	if kept, pruned := f.count(t, `SELECT COUNT(*) FROM outpost_audit WHERE subject_id = 'kept'`),
		f.count(t, `SELECT COUNT(*) FROM outpost_audit WHERE subject_id = 'pruned'`); kept != 1 || pruned != 0 {
		t.Fatalf("after pruning, %d entries 365 days old and %d 366 days old, want 1 and 0", kept, pruned)
	}
}

func TestAudit_EveryAction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	from := f.lastAudit(t)
	var want []logged
	ref := func(n int64) string { return strconv.FormatInt(n, 10) }

	// A spawn, of a task and of an item, is recorded on the child.
	f.push(t, f.a, f.task1, "c1")
	child := f.spawnedOK(t, f.task1, map[string]any{"brief": "a child task"})
	want = append(want, entry("task.spawn", f.a, "task", ref(child.Number), map[string]any{
		"parent": map[string]any{"kind": "task", "number": f.task1}, "child": map[string]any{"kind": "task", "number": child.Number}}))
	f.push(t, f.a, f.task2, "c2")
	childItem := f.spawnedOK(t, f.task2, map[string]any{"brief": "a child item"})
	want = append(want, entry("task.spawn", f.a, "item", ref(childItem.Number), map[string]any{
		"parent": map[string]any{"kind": "task", "number": f.task2}, "child": map[string]any{"kind": "item", "number": childItem.Number}}))

	// A decision's answer.
	var d decisions.Decision
	if err := events.WithTx(context.Background(), f.s.DB().SqlDB, func(tx *sql.Tx) error {
		var err error
		d, err = decisions.Create(context.Background(), tx, decisions.New{Kind: "origin", TaskNumber: f.task1, Title: "Try again?"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.do(t, f.a, http.MethodPost, path("decisions", d.ID, "answer"), map[string]any{"option": "retry"}, http.StatusOK)
	want = append(want, entry("decision.answer", f.a, "decision", d.ID, map[string]any{"kind": "origin", "option": "retry"}))

	// The owner's yes to a mention's grant.
	f.do(t, f.a, http.MethodPost, path("tasks", f.task1, "notes"), map[string]any{"text": "ask @c about it"}, http.StatusCreated)
	f.answer(t, f.a, f.text(t, `SELECT id FROM outpost_asks WHERE source LIKE 'mention_grant:%' AND state = 'open'`), "yes")
	want = append(want, entry("task.grant", f.a, "task", ref(f.task1), map[string]any{"user": f.c.ID, "role": "watcher"}))

	// A task's takeover and resume, an item's takeover and give-back.
	f.do(t, f.a, http.MethodPost, path("tasks", f.task2, "takeover"), nil, http.StatusOK)
	want = append(want, entry("task.takeover", f.a, "task", ref(f.task2), nil))
	f.do(t, f.a, http.MethodPost, path("tasks", f.task2, "resume"), nil, http.StatusAccepted)
	want = append(want, entry("task.resume", f.a, "task", ref(f.task2), nil))
	f.do(t, f.a, http.MethodPost, path("items", f.item1, "takeover"), nil, http.StatusOK)
	want = append(want, entry("item.takeover", f.a, "item", ref(f.item1), nil))
	f.do(t, f.a, http.MethodPost, path("items", f.item1, "give-back"), nil, http.StatusOK)
	want = append(want, entry("item.give_back", f.a, "item", ref(f.item1), nil))

	// An accept records the grant to the previous owner and offers the
	// open child task on.
	o := f.offered(t, f.a, "tasks", f.task1, f.b.Name)
	want = append(want, entry("offer.create", f.a, "offer", o.ID, map[string]any{"kind": "task", "ref": f.task1, "to": f.b.ID}))
	f.answer(t, f.b, f.requestOf(t, o.ID), "yes")
	childOffer := f.text(t, `SELECT id FROM outpost_offers WHERE kind = 'task' AND ref = ?`, child.Number)
	want = append(want,
		entry("task.grant", f.b, "task", ref(f.task1), map[string]any{"user": f.a.ID, "role": "driver"}),
		entry("offer.create", f.b, "offer", childOffer, map[string]any{"kind": "task", "ref": child.Number, "to": f.b.ID}),
		entry("offer.accept", f.b, "offer", o.ID, map[string]any{"kind": "task", "ref": f.task1, "to": f.b.ID}))

	// The reassign of an item, and of a task whose owner left.
	f.do(t, f.admin, http.MethodPatch, path("items", f.item1), map[string]any{"owner": f.b.Name}, http.StatusOK)
	want = append(want, entry("item.reassign", f.admin, "item", ref(f.item1), map[string]any{"from": f.a.ID, "to": f.b.ID}))
	f.exec(t, `UPDATE outpost_tasks SET owner_id = ? WHERE number = ?`, f.c.ID, f.task1)
	f.removeMember(t, f.c)
	f.waitTask(t, f.task1, "idle")
	f.do(t, f.admin, http.MethodPatch, path("tasks", f.task1), map[string]any{"owner": f.b.Name}, http.StatusOK)
	want = append(want, entry("task.reassign", f.admin, "task", ref(f.task1), map[string]any{"from": f.c.ID, "to": f.b.ID}))

	if diff := sameEntries(f.handsSince(t, from), want); diff != "" {
		t.Fatal(diff)
	}
}

func TestAudit_SharedTransaction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// refusing makes the audit log refuse the action's entries while fn
	// runs.
	refusing := func(action string, fn func()) {
		t.Helper()
		f.exec(t, fmt.Sprintf(`CREATE TRIGGER refuse_entry BEFORE INSERT ON outpost_audit WHEN NEW.action = '%s'
			BEGIN SELECT RAISE(ABORT, 'refused'); END`, action))
		defer f.exec(t, `DROP TRIGGER refuse_entry`)
		fn()
	}

	refusing("task.grant", func() {
		f.do(t, f.a, http.MethodPut, path("tasks", f.task1, "grants", f.b.Name), map[string]any{"role": "driver"}, http.StatusInternalServerError)
	})
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_task_grants WHERE task_number = ? AND user_id = ?`, f.task1, f.b.ID); n != 0 {
		t.Fatalf("a grant whose entry failed is stored %d times", n)
	}

	refusing("offer.create", func() {
		f.do(t, f.a, http.MethodPost, path("tasks", f.task1, "offer"), map[string]any{"to": f.b.Name}, http.StatusInternalServerError)
	})
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_offers`); n != 0 {
		t.Fatalf("an offer whose entry failed is stored %d times", n)
	}

	f.push(t, f.a, f.task1, "c1")
	refusing("task.spawn", func() {
		if r := f.spawn(t, f.task1, map[string]any{"brief": "a child"}); r.Status != http.StatusInternalServerError {
			t.Fatalf("spawning with the entry refused: %d %s", r.Status, r.Body)
		}
	})
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_tasks WHERE parent_kind = 'task'`) +
		f.count(t, `SELECT COALESCE(SUM(count), 0) FROM outpost_spawn_counts`); n != 0 {
		t.Fatalf("a spawn whose entry failed left %d children and counts", n)
	}

	f.removeMember(t, f.a)
	refusing("task.reassign", func() {
		f.do(t, f.admin, http.MethodPatch, path("tasks", f.task2), map[string]any{"owner": f.b.Name}, http.StatusInternalServerError)
	})
	if owner := f.text(t, `SELECT owner_id FROM outpost_tasks WHERE number = ?`, f.task2); owner != f.a.ID {
		t.Fatalf("a reassign whose entry failed moved task %d to %s", f.task2, owner)
	}
}
