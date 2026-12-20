package asks_test

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// tb is what the helpers need of a test, met by *testing.T and *rapid.T.
type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// row is an ask the tests store directly.
type row struct {
	id, typ  string
	task     int64 // 0 for an item's
	kind     string
	text, to string
	state    string
	at       time.Time
}

// insert stores the asks as they are.
func (f *fixture) insert(t tb, rows ...row) {
	t.Helper()
	for _, r := range rows {
		var task, item any = r.task, nil
		if r.task == 0 {
			task, item = nil, "it-1"
		}
		options := `[]`
		if r.typ == "decision" {
			options = `["approve","revise","abandon"]`
		}
		if _, err := f.DB().SqlDB.Exec(`INSERT INTO outpost_asks (id, type, task_number, item_ref, kind, text, options, to_id, state,
			source, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'test', ?)`,
			r.id, r.typ, task, item, r.kind, r.text, options, r.to, r.state, r.at.UTC().Format(audit.TimeLayout)); err != nil {
			t.Fatal(err)
		}
	}
}

// setState stores task n's state as it is; archived also sets archived_at.
func (f *fixture) setState(t tb, n int64, state string) {
	t.Helper()
	f.setHeld(t, n, state, "")
}

// setHeld sets task n's state, held by the member heldBy ("" for none).
func (f *fixture) setHeld(t tb, n int64, state, heldBy string) {
	t.Helper()
	var archived any
	if state == "archived" {
		archived = f.clock.Now().UTC().Format(audit.TimeLayout)
	}
	if _, err := f.DB().SqlDB.Exec(`UPDATE outpost_tasks SET state = ?, archived_at = ?, held_by = ? WHERE number = ?`, state, archived, heldBy, n); err != nil {
		t.Fatal(err)
	}
}

// statusOf is task n's status in its view and in the list, as key reads
// them; the list's is "-" when the task is not listed.
func (f *fixture) statusOf(t testing.TB, key string, n int64) (view, list string) {
	t.Helper()
	var v struct {
		Status string `json:"status"`
	}
	r := f.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%d", n), key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET task %d: status %d: %s", n, r.Status, r.Body)
	}
	r.JSON(t, &v)
	var l struct {
		Tasks []struct {
			Number int64  `json:"number"`
			Status string `json:"status"`
		} `json:"tasks"`
	}
	f.Do(t, http.MethodGet, "/api/v1/tasks", key, nil).JSON(t, &l)
	list = "-"
	for _, x := range l.Tasks {
		if x.Number == n {
			list = x.Status
		}
	}
	return v.Status, list
}

// refStatus is the status the rule gives, the reference of the tests.
func refStatus(state string, heldBy tasks.UserRef, all []asks.Ask, viewer string) string {
	switch state {
	case "archived":
		return "Finished"
	case "failed":
		return "Failed"
	case "held":
		if heldBy.ID == viewer {
			return "Needs you"
		}
		return "Waiting on " + heldBy.Username
	}
	var open []asks.Ask
	for _, a := range all {
		if a.State == "open" {
			open = append(open, a)
		}
	}
	if slices.ContainsFunc(open, func(a asks.Ask) bool { return a.ToID == viewer }) {
		return "Needs you"
	}
	if len(open) > 0 {
		oldest := slices.MinFunc(open, func(a, b asks.Ask) int {
			return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
		})
		return "Waiting on " + oldest.ToUsername
	}
	switch state {
	case "queued":
		return "Queued"
	case "starting", "working":
		return "Working"
	}
	return "Idle"
}

func TestStatus_Table(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cID, _ := f.MakeMember(t, "cyd")
	t0 := f.clock.Now()
	for _, tc := range []struct {
		name  string
		state string
		asks  []row
		want  string
	}{
		{"archived with an open decision", "archived", []row{{id: "d1", typ: "decision", task: 1, kind: "plan", text: "Plan", to: f.A.ID, state: "open", at: t0}}, "Finished"},
		{"failed", "failed", nil, "Failed"},
		{"idle with a request to A", "idle", []row{{id: "r1", typ: "request", task: 1, kind: "question", text: "Q", to: f.A.ID, state: "open", at: t0}}, "Needs you"},
		{"idle with an approval to B", "idle", []row{{id: "d2", typ: "decision", task: 1, kind: "approval", text: "OK?", to: f.B.ID, state: "open", at: t0}}, "Waiting on bob"},
		{"queued", "queued", nil, "Queued"},
		{"starting", "starting", nil, "Working"},
		{"working", "working", nil, "Working"},
		{"asleep", "asleep", nil, "Idle"},
		{"idle", "idle", nil, "Idle"},
		{"held by B, with a request to A", "held", []row{{id: "r4", typ: "request", task: 1, kind: "question", text: "Q", to: f.A.ID, state: "open", at: t0}}, "Waiting on bob"},
		{"idle, waiting on the oldest", "idle", []row{
			{id: "r3", typ: "request", task: 1, kind: "question", text: "Later", to: cID, state: "open", at: t0.Add(time.Minute)},
			{id: "r2", typ: "request", task: 1, kind: "question", text: "First", to: f.B.ID, state: "open", at: t0},
		}, "Waiting on bob"},
	} {
		if _, err := f.DB().SqlDB.Exec(`DELETE FROM outpost_asks`); err != nil {
			t.Fatal(err)
		}
		heldBy := ""
		if tc.state == "held" {
			heldBy = f.B.ID
		}
		f.setHeld(t, 1, tc.state, heldBy)
		f.insert(t, tc.asks...)
		view, list := f.statusOf(t, f.A.Key, 1)
		if view != tc.want || (list != "-" && list != tc.want) {
			t.Fatalf("%s: the view's status %q, the list's %q, want %q", tc.name, view, list, tc.want)
		}
		if tc.state != "archived" && list != tc.want {
			t.Fatalf("%s: the list's status %q, want %q", tc.name, list, tc.want)
		}
	}
}

func TestStatus_Rule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cID, _ := f.MakeMember(t, "cyd")
	names := map[string]string{f.A.ID: "ada", f.B.ID: "bob", cID: "cyd"}
	members := []string{f.A.ID, f.B.ID, cID}
	t0 := f.clock.Now()
	rapid.Check(t, func(rt *rapid.T) {
		state := rapid.SampledFrom([]string{"queued", "starting", "working", "idle", "asleep", "failed", "archived", "held"}).Draw(rt, "state")
		var heldBy tasks.UserRef
		if state == "held" {
			heldBy.ID = rapid.SampledFrom(members).Draw(rt, "holder")
			heldBy.Username = names[heldBy.ID]
		}
		n := rapid.IntRange(0, 4).Draw(rt, "asks")
		var all []asks.Ask
		var rows []row
		for i := range n {
			to := rapid.SampledFrom(members).Draw(rt, "to")
			st := rapid.SampledFrom([]string{"open", "answered", "cancelled"}).Draw(rt, "state")
			at := t0.Add(time.Duration(rapid.IntRange(0, 3).Draw(rt, "minute")) * time.Minute)
			id := fmt.Sprintf("a%d-%d", rapid.IntRange(0, 9).Draw(rt, "id"), i)
			all = append(all, asks.Ask{ID: id, Type: "request", TaskNumber: 1, Kind: "question", Text: "Q", ToID: to,
				ToUsername: names[to], State: st, CreatedAt: at.UTC().Format(audit.TimeLayout)})
			rows = append(rows, row{id: id, typ: "request", task: 1, kind: "question", text: "Q", to: to, state: st, at: at})
		}
		for _, viewer := range []string{f.A.ID, f.B.ID} {
			if got, want := asks.Status(state, heldBy, all, viewer), refStatus(state, heldBy, all, viewer); got != want {
				rt.Fatalf("Status(%s, %+v, %s) = %q, want %q", state, all, names[viewer], got, want)
			}
		}
		if _, err := f.DB().SqlDB.Exec(`DELETE FROM outpost_asks`); err != nil {
			rt.Fatal(err)
		}
		f.setHeld(rt, 1, state, heldBy.ID)
		f.insert(rt, rows...)
		want := refStatus(state, heldBy, all, f.A.ID)
		view, list := f.statusOf(t, f.A.Key, 1)
		if view != want || (list != "-" && list != want) || (state != "archived" && list != want) {
			rt.Fatalf("state %s, asks %+v: the view's status %q, the list's %q, want %q", state, all, view, list, want)
		}
	})
}
