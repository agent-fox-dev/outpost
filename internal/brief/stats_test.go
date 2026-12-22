package brief_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// stats is GET /stats's answer.
type stats struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Days  int    `json:"days"`
	Tasks struct {
		Created  int `json:"created"`
		Finished int `json:"finished"`
	} `json:"tasks"`
	Items struct {
		Created   int `json:"created"`
		Done      int `json:"done"`
		Abandoned int `json:"abandoned"`
		Reverted  int `json:"reverted"`
	} `json:"items"`
	Landings int `json:"landings"`
	Tokens   struct {
		Input  int64 `json:"input"`
		Output int64 `json:"output"`
	} `json:"tokens"`
	ByMember []struct {
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
		Tokens struct {
			Input  int64 `json:"input"`
			Output int64 `json:"output"`
		} `json:"tokens"`
	} `json:"by_member"`
}

// summary is the counts and the members' tokens on one line.
func (s stats) summary() string {
	out := fmt.Sprintf("days %d tasks %d/%d items %d/%d/%d/%d landings %d tokens %d/%d by", s.Days,
		s.Tasks.Created, s.Tasks.Finished, s.Items.Created, s.Items.Done, s.Items.Abandoned, s.Items.Reverted,
		s.Landings, s.Tokens.Input, s.Tokens.Output)
	for _, m := range s.ByMember {
		out += fmt.Sprintf(" %s %d/%d", m.User.Username, m.Tokens.Input, m.Tokens.Output)
	}
	return out
}

// seedStats writes, over the 10 days before now, tasks, items, their
// moves, land rows and usage on the workspaces p and g, for the members
// a, b and c and a team key.
func seedStats(t *testing.T, f *fixture, c member) {
	t.Helper()
	p, g := f.workspace(t, "p"), f.workspace(t, "g")
	now := f.clock.Now()
	in := now.Add(-2 * 24 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	out := now.Add(-8 * 24 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	task := func(n int, ws, owner, created string, archived any) {
		f.exec(t, `INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt,
			owner_id, account_id, state, archived_at, created_at)
			VALUES (?, ?, 't', ?, 'main', 'b', 'claude-code', 'sonnet', 'p', ?, '', 'stopped', ?, ?)`,
			fmt.Sprintf("task-%d", n), n, ws, owner, archived, created)
	}
	task(101, p, f.a.ID, in, in)
	task(102, g, f.b.ID, in, nil)
	task(103, p, f.a.ID, out, in)
	task(104, p, f.a.ID, out, out)
	item := func(n int, ws, owner, created string) {
		f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, branch, created_at, updated_at)
			VALUES (?, ?, 'change', 'i', 'i', 'new', ?, 'b', ?, ?)`, n, ws, owner, created, created)
	}
	item(201, p, f.a.ID, in)
	item(202, g, f.b.ID, in)
	item(203, p, f.a.ID, out)
	item(204, p, f.a.ID, out)
	move := func(n int, from, to, event, at string) {
		f.exec(t, `INSERT INTO outpost_item_moves (item_number, from_state, to_state, event, at) VALUES (?, ?, ?, ?, ?)`,
			n, from, to, event, at)
	}
	move(201, "publishing", "done", "published", in)
	move(202, "ready", "abandoned", "abandon", in)
	move(203, "publishing", "done", "published", out)
	move(203, "verifying", "planning", "reverted", in)
	move(204, "ready", "abandoned", "abandon", out)
	land := func(n, attempt int, result, at string) {
		f.exec(t, `INSERT INTO outpost_item_lands (item_number, version, attempt, result, created_at) VALUES (?, 1, ?, ?, ?)`,
			n, attempt, result, at)
	}
	land(201, 1, "conflict", in)
	land(201, 2, "landed", in)
	land(203, 1, "landed", in)
	land(202, 1, "failed", in)
	land(204, 1, "landed", out)
	usage := func(task int, user any, input, output int, at string) {
		f.exec(t, `INSERT INTO outpost_turn_usage (task_number, turn, user_id, account_id, input_tokens, output_tokens, created_at)
			VALUES (?, 1, ?, 'acct', ?, ?, ?)`, task, user, input, output, at)
	}
	usage(101, f.a.ID, 1000, 100, in)
	usage(102, f.b.ID, 300, 30, in)
	usage(101, nil, 50, 5, in)
	usage(102, c.ID, 330, 11, in)
	usage(101, f.a.ID, 9999, 9, out)
	session := func(id string, n int, input, output int, at string) {
		f.exec(t, `INSERT INTO outpost_item_sessions (id, item_number, step, state, started_at, ended_at, input_tokens, output_tokens)
			VALUES (?, ?, 'implementation', 'ended', ?, ?, ?, ?)`, id, n, at, at, input, output)
	}
	session("s201", 201, 200, 20, in)
	session("s202", 202, 10, 1, in)
	session("s203", 203, 7777, 7, out)
}

func TestStats(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var c member
	c.Name = "c"
	c.ID, c.Key = f.s.MakeMember(t, "c")
	seedStats(t, f, c)
	get := func(query string) stats {
		t.Helper()
		r := f.do(t, f.b, http.MethodGet, "/api/v1/stats"+query, nil)
		if r.Status != http.StatusOK {
			t.Fatalf("GET /stats%s: %d %s", query, r.Status, r.Body)
		}
		var s stats
		r.JSON(t, &s)
		return s
	}
	all := "days 7 tasks 2/2 items 2/1/1/1 landings 2 tokens 1890/167 by a 1200/120 b 310/31 c 330/11"
	for _, q := range []string{"?days=7", ""} {
		if got := get(q); got.summary() != all {
			t.Fatalf("GET /stats%s:\n got %s\nwant %s", q, got.summary(), all)
		}
	}
	s := get("?days=7")
	now := f.clock.Now()
	if s.To != now.UTC().Format("2006-01-02T15:04:05.000Z") || s.From != now.Add(-7*24*time.Hour).UTC().Format("2006-01-02T15:04:05.000Z") {
		t.Fatalf("the window is %s to %s", s.From, s.To)
	}
	if s.ByMember[0].User.ID != f.a.ID {
		t.Fatalf("by_member[0] is %+v, want a", s.ByMember[0].User)
	}
	if got, want := get("?days=7&workspace=p").summary(), "days 7 tasks 1/2 items 1/1/0/1 landings 2 tokens 1250/125 by a 1200/120"; got != want {
		t.Fatalf("on p:\n got %s\nwant %s", got, want)
	}
	if got, want := get("?days=10").summary(),
		"days 10 tasks 4/3 items 4/2/2/1 landings 3 tokens 19666/183 by a 18976/136 b 310/31 c 330/11"; got != want {
		t.Fatalf("over 10 days:\n got %s\nwant %s", got, want)
	}
	for _, q := range []string{"?days=1", "?days=90"} {
		if got := get(q); got.Days == 0 {
			t.Fatalf("GET /stats%s answered no days", q)
		}
	}
}

func TestStats_Rejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, q := range []string{"days=0", "days=91", "days=x", "days=7.5"} {
		wantError(t, f.do(t, f.a, http.MethodGet, "/api/v1/stats?"+q, nil), http.StatusBadRequest, "days must be 1 to 90")
	}
	wantError(t, f.do(t, f.a, http.MethodGet, "/api/v1/stats?workspace=nope", nil), http.StatusNotFound, "workspace not found")
}
