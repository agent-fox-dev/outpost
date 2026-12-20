package asks_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
)

// inboxAsk is an ask as the inbox lists it.
type inboxAsk struct {
	Type       string   `json:"type"`
	ID         string   `json:"id"`
	TaskNumber *int64   `json:"task_number"`
	ItemRef    *string  `json:"item_ref"`
	Kind       string   `json:"kind"`
	Text       string   `json:"text"`
	Options    []string `json:"options"`
	To         struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"to"`
	CreatedAt string `json:"created_at"`
}

type inbox struct {
	NeedsYou  []inboxAsk `json:"needs_you"`
	WaitingOn []inboxAsk `json:"waiting_on"`
}

// inboxOf reads the member's inbox.
func (f *fixture) inboxOf(t testing.TB, key string) inbox {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/me/inbox", key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /me/inbox: status %d: %s", r.Status, r.Body)
	}
	var in inbox
	r.JSON(t, &in)
	if in.NeedsYou == nil || in.WaitingOn == nil {
		t.Fatalf("an inbox list is null: %s", r.Body)
	}
	return in
}

func ids(l []inboxAsk) []string {
	out := []string{}
	for _, a := range l {
		out = append(out, a.ID)
	}
	return out
}

// decide creates a decision in a transaction with the server's clock.
func (f *fixture) decide(t *testing.T, n decisions.New) decisions.Decision {
	t.Helper()
	ctx := clock.With(context.Background(), f.clock.Now)
	tx, err := f.DB().SqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	d, err := decisions.Create(ctx, tx, n)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("creating %+v: %v", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestInbox_Lists(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	req := f.asked(t, map[string]any{"kind": "question", "question": "Why?"})
	f.clock.Advance(time.Minute)
	plan := f.decide(t, decisions.New{Kind: "plan", TaskNumber: f.n, Title: "The plan"})
	f.clock.Advance(time.Minute)
	approval := f.decide(t, decisions.New{Kind: "approval", TaskNumber: f.n, Title: "Approve", To: f.B.ID})

	a := f.inboxOf(t, f.A.Key)
	if !slices.Equal(ids(a.NeedsYou), []string{req.ID, plan.ID}) || !slices.Equal(ids(a.WaitingOn), []string{approval.ID}) {
		t.Fatalf("ada's inbox: needs %v, waiting on %v", ids(a.NeedsYou), ids(a.WaitingOn))
	}
	first, w := a.NeedsYou[0], a.WaitingOn[0]
	if first.Type != "request" || first.TaskNumber == nil || *first.TaskNumber != f.n || first.ItemRef != nil ||
		first.Kind != "question" || first.Text != "Why?" || first.Options == nil || len(first.Options) != 0 ||
		first.To.ID != f.A.ID || first.To.Username != "ada" || first.CreatedAt != req.CreatedAt {
		t.Fatalf("the request in ada's inbox: %+v", first)
	}
	if a.NeedsYou[1].Type != "decision" || a.NeedsYou[1].Kind != "plan" || a.NeedsYou[1].Text != "The plan" ||
		!slices.Equal(a.NeedsYou[1].Options, []string{"approve", "revise", "abandon"}) {
		t.Fatalf("the plan in ada's inbox: %+v", a.NeedsYou[1])
	}
	if w.Type != "decision" || w.Kind != "approval" || w.To.ID != f.B.ID || w.To.Username != "bob" {
		t.Fatalf("the approval ada waits on: %+v", w)
	}
	b := f.inboxOf(t, f.B.Key)
	if !slices.Equal(ids(b.NeedsYou), []string{approval.ID}) || len(b.WaitingOn) != 0 {
		t.Fatalf("bob's inbox: needs %v, waiting on %v", ids(b.NeedsYou), ids(b.WaitingOn))
	}

	if r := f.answer(t, f.A.Key, req.ID, "because"); r.Status != http.StatusOK {
		t.Fatalf("answering: status %d", r.Status)
	}
	if a := f.inboxOf(t, f.A.Key); !slices.Equal(ids(a.NeedsYou), []string{plan.ID}) {
		t.Fatalf("after the answer ada needs %v", ids(a.NeedsYou))
	}
	if r := f.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", f.n), f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d", r.Status)
	}
	a, b = f.inboxOf(t, f.A.Key), f.inboxOf(t, f.B.Key)
	if len(a.NeedsYou)+len(a.WaitingOn)+len(b.NeedsYou)+len(b.WaitingOn) != 0 {
		t.Fatalf("after the archive: ada %+v, bob %+v", a, b)
	}
	// A decision made for the archived task does not reach the inbox.
	f.decide(t, decisions.New{Kind: "plan", TaskNumber: f.n, Title: "Too late"})
	f.decide(t, decisions.New{Kind: "approval", TaskNumber: f.n, Title: "Too late", To: f.B.ID})
	a, b = f.inboxOf(t, f.A.Key), f.inboxOf(t, f.B.Key)
	if len(a.NeedsYou)+len(a.WaitingOn)+len(b.NeedsYou)+len(b.WaitingOn) != 0 {
		t.Fatalf("decisions made after the archive: ada %+v, bob %+v", a, b)
	}
}

func TestInbox_Rule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for range 2 {
		n := f.CreateTask(t, f.A.Key, "hello")
		f.WaitState(t, n, "idle")
	}
	cID, cKey := f.MakeMember(t, "cyd")
	all := []string{f.A.ID, f.B.ID, cID}
	keys := map[string]string{f.A.ID: f.A.Key, f.B.ID: f.B.Key, cID: cKey}
	t0 := f.clock.Now()
	rapid.Check(t, func(rt *rapid.T) {
		members := all[:rapid.IntRange(2, 3).Draw(rt, "members")]
		owners := map[int64]string{}
		for n := range int64(rapid.IntRange(1, 3).Draw(rt, "tasks")) {
			owners[n+1] = rapid.SampledFrom(members).Draw(rt, "owner")
			if _, err := f.DB().SqlDB.Exec(`UPDATE outpost_tasks SET owner_id = ? WHERE number = ?`, owners[n+1], n+1); err != nil {
				rt.Fatal(err)
			}
		}
		if _, err := f.DB().SqlDB.Exec(`DELETE FROM outpost_asks`); err != nil {
			rt.Fatal(err)
		}
		var rows []row
		for i := range rapid.IntRange(0, 8).Draw(rt, "asks") {
			task := rapid.Int64Range(0, int64(len(owners))).Draw(rt, "task") // 0: an item's decision
			typ := "decision"
			if task != 0 && rapid.Bool().Draw(rt, "request") {
				typ = "request"
			}
			rows = append(rows, row{
				id: fmt.Sprintf("x%d-%d", rapid.IntRange(0, 9).Draw(rt, "id"), i), typ: typ, task: task, kind: "plan", text: "T",
				to: rapid.SampledFrom(members).Draw(rt, "to"), state: rapid.SampledFrom([]string{"open", "answered", "cancelled"}).Draw(rt, "state"),
				at: t0.Add(time.Duration(rapid.IntRange(0, 3).Draw(rt, "minute")) * time.Minute),
			})
		}
		f.insert(rt, rows...)
		byTime := func(a, b row) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.id, b.id)) }
		slices.SortFunc(rows, byTime)
		for _, m := range all {
			needs, waiting := []string{}, []string{}
			for _, r := range rows {
				if r.state != "open" {
					continue
				}
				if r.to == m {
					needs = append(needs, r.id)
				} else if r.task != 0 && owners[r.task] == m {
					waiting = append(waiting, r.id)
				}
			}
			in := f.inboxOf(t, keys[m])
			if !slices.Equal(ids(in.NeedsYou), needs) || !slices.Equal(ids(in.WaitingOn), waiting) {
				rt.Fatalf("member %s, owners %v, asks %+v: needs %v want %v, waiting on %v want %v",
					m, owners, rows, ids(in.NeedsYou), needs, ids(in.WaitingOn), waiting)
			}
		}
	})
}

// TestInbox_Sections registers sections every inbox carries, so it runs
// alone, before the parallel tests.
func TestInbox_Sections(t *testing.T) {
	f := newFixture(t)
	unregister, err := asks.RegisterInboxSection("extra", func(ctx context.Context, userID string) (any, error) {
		if userID == f.A.ID {
			return []map[string]int{{"x": 1}}, nil
		}
		return []map[string]int{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unregister)
	var got map[string]any
	f.Do(t, http.MethodGet, "/api/v1/me/inbox", f.A.Key, nil).JSON(t, &got)
	if fmt.Sprint(got["extra"]) != "[map[x:1]]" {
		t.Fatalf("ada's inbox: %v", got)
	}
	f.Do(t, http.MethodGet, "/api/v1/me/inbox", f.B.Key, nil).JSON(t, &got)
	if fmt.Sprint(got["extra"]) != "[]" {
		t.Fatalf("bob's inbox: %v", got)
	}
	// mentions is the mentions package's own.
	for _, name := range []string{"extra", "mentions", "needs_you", "waiting_on"} {
		if _, err := asks.RegisterInboxSection(name, nil); err == nil || err.Error() != "inbox section "+name+" exists" {
			t.Fatalf("registering %s: %v", name, err)
		}
	}

	// A section that fails fails the inbox.
	broken, err := asks.RegisterInboxSection("broken", func(context.Context, string) (any, error) { return nil, errors.New("down") })
	if err != nil {
		t.Fatal(err)
	}
	if r := f.Do(t, http.MethodGet, "/api/v1/me/inbox", f.A.Key, nil); r.Status != http.StatusInternalServerError {
		t.Fatalf("with a failing section: status %d", r.Status)
	}
	broken()
	if r := f.Do(t, http.MethodGet, "/api/v1/me/inbox", f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("after unregistering it: status %d", r.Status)
	}
}
