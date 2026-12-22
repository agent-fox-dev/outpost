package brief_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// member is a member of the fixture's team: their id, username and API
// key.
type member struct {
	ID, Name, Key string
}

// fixture is a test server on the local engine with the fake agent, no
// item loop and no brief loop: the members a and b with claude-code
// accounts and an Admin, and the Git workspace q with a spec root.
type fixture struct {
	s     *servertest.Server
	local *enginetest.Local
	clock *servertest.Clock

	admin, a, b member
}

// newFixture starts the server and builds the fixture.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	local := enginetest.New()
	t.Cleanup(func() { _ = local.Close() })
	local.PathDirs(agenttest.Install(t))
	f := &fixture{local: local, clock: servertest.NewClock()}
	f.s = servertest.New(t, servertest.WithEngine(local), servertest.WithClock(f.clock),
		servertest.WithOptions(func(o *server.Options) {
			o.ItemTick, o.BriefTick = -1, -1
			o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
		}))
	f.s.Tasks().SetSessionURL(func() string { return f.s.URL })
	f.admin.ID, f.admin.Key = f.s.AdminKey(t)
	f.a.Name, f.b.Name = "a", "b"
	f.a.ID, f.a.Key = f.s.MakeMember(t, "a")
	f.b.ID, f.b.Key = f.s.MakeMember(t, "b")
	f.s.ConnectAccount(t, f.a.Key, "claude-code", "api_key", "a-key")
	f.s.ConnectAccount(t, f.b.Key, "claude-code", "api_key", "b-key")
	f.workspace(t, "q")
	f.exec(t, `UPDATE outpost_workspaces SET spec_root = 1, items_allowed = 1, items_reason = '' WHERE name = 'q'`)
	return f
}

// workspace registers a Git workspace of the name on a repository of its
// own and answers its id.
func (f *fixture) workspace(t *testing.T, name string) string {
	t.Helper()
	repo := gitrepo.New(t)
	r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": name, "hub": "git", "repo": gitrepo.ServeHTTP(t, "127.0.0.1:0", repo).RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": "registry.test/outpost/" + name + ":1",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering %s: %d %s", name, r.Status, r.Body)
	}
	var v struct {
		ID string `json:"id"`
	}
	r.JSON(t, &v)
	return v.ID
}

// do sends the request as m and answers the response.
func (f *fixture) do(t *testing.T, m member, method, path string, body any) *servertest.Response {
	t.Helper()
	return f.s.Do(t, method, path, m.Key, body)
}

// exec runs the statement on the server's database.
func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.s.DB().SqlDB.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// count answers the query's count.
func (f *fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.s.DB().SqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// createTask creates a claude-code task of the member on q, waits for its
// first turn and answers its number.
func (f *fixture) createTask(t *testing.T, m member) int64 {
	t.Helper()
	r := f.do(t, m, http.MethodPost, "/api/v1/tasks", map[string]any{
		"workspace": "q", "prompt": "say hi", "agent": "claude-code", "model": "sonnet"})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: %d %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	f.waitResults(t, v.Number, 1)
	return v.Number
}

// results counts the results in task n's transcript.
func (f *fixture) results(t *testing.T, n int64) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.kind = 'result'`, n)
}

// waitResults waits until task n has the results and is idle.
func (f *fixture) waitResults(t *testing.T, n int64, want int) {
	t.Helper()
	eventually(t, fmt.Sprintf("task %d has %d results and is idle", n, want), func() bool {
		return f.results(t, n) >= want && f.count(t, `SELECT COUNT(*) FROM outpost_tasks WHERE number = ? AND state = 'idle'`, n) == 1
	})
}

// usage gives task n's fake agent the usages of its next results.
func (f *fixture) usage(t *testing.T, n int64, u ...agenttest.Usage) {
	t.Helper()
	home := filepath.Join(f.local.VolumeDir(fmt.Sprintf("outpost-task-%d", n)), "home")
	data, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, agenttest.UsageFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// say sends the text to task n as m and waits for its turn's result.
func (f *fixture) say(t *testing.T, m member, n int64, text string) {
	t.Helper()
	before := f.results(t, n)
	if r := f.do(t, m, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/messages", n), map[string]any{"text": text}); r.Status != http.StatusAccepted && r.Status != http.StatusOK && r.Status != http.StatusCreated {
		t.Fatalf("sending to task %d: %d %s", n, r.Status, r.Body)
	}
	f.waitResults(t, n, before+1)
}

// createItem creates an unplanned item of the member on q and answers its
// number.
func (f *fixture) createItem(t *testing.T, m member, title string) int64 {
	t.Helper()
	r := f.do(t, m, http.MethodPost, "/api/v1/items", map[string]any{
		"workspace": "q", "kind": "change", "title": title, "text": "Do " + title, "plan": false})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: %d %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// ctx is a context of the server's clock and its runner, as the item
// loop's.
func (f *fixture) ctx() context.Context {
	return tasks.WithRunner(clock.With(context.Background(), f.clock.Now), f.s.Tasks())
}

// move puts item n in the state from and moves it by the event, as the
// item engine does, waiting for the move to be recorded.
func (f *fixture) move(t *testing.T, n int64, from, event string) {
	t.Helper()
	f.exec(t, `UPDATE outpost_items SET state = ?, hold = '' WHERE number = ?`, from, n)
	before := f.count(t, `SELECT COUNT(*) FROM outpost_item_moves WHERE item_number = ?`, n)
	f.tx(t, func(tx *sql.Tx) error { return items.Move(f.ctx(), tx, n, event) })
	eventually(t, fmt.Sprintf("item %d's move %s is recorded", n, event), func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_item_moves WHERE item_number = ?`, n) > before
	})
}

// tx runs fn in a transaction of the server's database.
func (f *fixture) tx(t *testing.T, fn func(tx *sql.Tx) error) {
	t.Helper()
	tx, err := f.s.DB().SqlDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// eventually polls cond every 20 ms until it holds, failing the test with
// what after 30 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 30 s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// wantError fails the test unless the response has the status and the
// message.
func wantError(t *testing.T, r *servertest.Response, status int, message string) {
	t.Helper()
	if r.Status != status || r.ErrorMessage() != message {
		t.Fatalf("got %d %q, want %d %q: %s", r.Status, r.ErrorMessage(), status, message, r.Body)
	}
}

// settings is a brief's settings as the API answers them.
type settings struct {
	Time *string `json:"time"`
	TZ   string  `json:"tz"`
}

func (s settings) String() string {
	if s.Time == nil {
		return "off " + s.TZ
	}
	return *s.Time + " " + s.TZ
}

func TestBrief_Settings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	patch := func(m member, body map[string]any) *servertest.Response {
		return f.do(t, m, http.MethodPatch, "/api/v1/me/brief", body)
	}
	get := func(m member) settings {
		t.Helper()
		r := f.do(t, m, http.MethodGet, "/api/v1/me/brief/settings", nil)
		if r.Status != http.StatusOK {
			t.Fatalf("GET settings: %d %s", r.Status, r.Body)
		}
		var s settings
		r.JSON(t, &s)
		return s
	}
	wantSettings := func(r *servertest.Response, want string) {
		t.Helper()
		if r.Status != http.StatusOK {
			t.Fatalf("PATCH: %d %s", r.Status, r.Body)
		}
		var s settings
		r.JSON(t, &s)
		if s.String() != want {
			t.Fatalf("PATCH answered %s, want %s", s, want)
		}
	}

	if s := get(f.a); s.String() != "off UTC" {
		t.Fatalf("the default is %s, want off UTC", s)
	}
	wantSettings(patch(f.a, map[string]any{"time": "08:30", "tz": "Europe/Berlin"}), "08:30 Europe/Berlin")
	if s := get(f.a); s.String() != "08:30 Europe/Berlin" {
		t.Fatalf("the stored settings are %s", s)
	}
	wantSettings(patch(f.a, map[string]any{"time": nil}), "off Europe/Berlin")
	for _, bad := range []string{"24:00", "8:30", "08:60", "08:75", "x"} {
		wantError(t, patch(f.a, map[string]any{"time": bad}), http.StatusBadRequest, "time must be HH:MM")
	}
	wantSettings(patch(f.a, map[string]any{"time": "23:59"}), "23:59 Europe/Berlin")
	wantSettings(patch(f.a, map[string]any{"time": "00:00"}), "00:00 Europe/Berlin")
	wantSettings(patch(f.a, map[string]any{"time": "07:00"}), "07:00 Europe/Berlin")
	wantError(t, patch(f.a, map[string]any{"time": "x", "tz": "Mars/Base"}), http.StatusBadRequest, "time must be HH:MM")
	wantError(t, patch(f.a, map[string]any{"tz": "Mars/Base"}), http.StatusBadRequest, "unknown time zone Mars/Base")
	if s := get(f.a); s.String() != "07:00 Europe/Berlin" {
		t.Fatalf("a refusal changed the settings: %s", s)
	}
	wantSettings(patch(f.b, map[string]any{"time": "07:00"}), "07:00 UTC")
}

// briefView is GET /me/brief's answer.
type briefView struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Text     string `json:"text"`
	Finished []struct {
		Kind   string `json:"kind"`
		Number int64  `json:"number"`
		What   string `json:"what"`
	} `json:"finished"`
	Waiting []struct {
		Type  string `json:"type"`
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"waiting"`
	Spent struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
		By           []struct {
			Kind   string `json:"kind"`
			Ref    int64  `json:"ref"`
			Tokens int64  `json:"tokens"`
		} `json:"by"`
	} `json:"spent"`
}

func TestBrief_Sends(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	// The brief's instant: 01:00 in Kolkata, three days on.
	day := f.clock.Now().In(kolkata).AddDate(0, 0, 3)
	at := time.Date(day.Year(), day.Month(), day.Day(), 1, 0, 0, 0, kolkata)
	if r := f.do(t, f.a, http.MethodPatch, "/api/v1/me/brief", map[string]any{"time": "01:00", "tz": "Asia/Kolkata"}); r.Status != http.StatusOK {
		t.Fatalf("PATCH: %d %s", r.Status, r.Body)
	}

	task := f.createTask(t, f.a)
	if r := f.do(t, f.a, http.MethodPut, fmt.Sprintf("/api/v1/tasks/%d/grants/b", task), map[string]any{"role": "driver"}); r.Status != http.StatusOK {
		t.Fatalf("granting b driver: %d %s", r.Status, r.Body)
	}
	five, six, seven, eight, nine := f.createItem(t, f.a, "five"), f.createItem(t, f.a, "six"), f.createItem(t, f.a, "seven"),
		f.createItem(t, f.a, "eight"), f.createItem(t, f.a, "nine")

	// 25 hours before: outside the window.
	f.clock.Set(at.Add(-25 * time.Hour))
	f.usage(t, task, agenttest.Usage{InputTokens: 4000})
	f.say(t, f.a, task, "old")
	f.move(t, six, items.StatePublishing, items.EventPublished)

	// 12 hours before.
	f.clock.Set(at.Add(-12 * time.Hour))
	f.usage(t, task, agenttest.Usage{InputTokens: 1000, OutputTokens: 200}, agenttest.Usage{InputTokens: 500, OutputTokens: 100},
		agenttest.Usage{InputTokens: 70, OutputTokens: 30})
	f.say(t, f.a, task, "one")
	f.say(t, f.a, task, "two")
	f.say(t, f.b, task, "three")
	bTask := f.createTask(t, f.b)
	f.move(t, five, items.StatePublishing, items.EventPublished)
	f.move(t, seven, items.StateLanding, items.EventLanded)
	f.move(t, eight, items.StateVerifying, items.EventReverted)
	f.move(t, nine, items.StateReady, items.EventAbandon)
	stamp := f.clock.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	f.exec(t, `INSERT INTO outpost_item_sessions (id, item_number, step, state, started_at, ended_at, input_tokens, output_tokens)
		VALUES ('s5', ?, 'implementation', 'ended', ?, ?, 300, 45)`, five, stamp, stamp)
	var d, r string
	f.tx(t, func(tx *sql.Tx) error {
		dd, err := decisions.Create(context.Background(), tx, decisions.New{Kind: "plan", TaskNumber: task, Title: "Pick one"})
		if err != nil {
			return err
		}
		rr, err := asks.CreateRequest(context.Background(), tx, asks.RequestSpec{TaskNumber: task, Kind: "confirm", Question: "Go on?", To: f.a.ID})
		d, r = dd.ID, rr.ID
		return err
	})
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_turn_usage WHERE task_number = ? AND user_id = ?`, task, f.b.ID); got != 1 {
		t.Fatalf("%d of task %d's turns on b's account, want 1", got, task)
	}

	f.clock.Set(at)
	f.s.Brief().RunOnce(f.ctx())
	want := strings.Join([]string{"Finished:", fmt.Sprintf("task %d: 3 turns finished", task),
		fmt.Sprintf("item %d: done", five), fmt.Sprintf("item %d: landed", seven), fmt.Sprintf("item %d: reverted", eight),
		fmt.Sprintf("item %d: abandoned", nine), "Needs you: 2", "Spent: 2145 tokens"}, "\n")
	sent := func() [][3]string {
		rows, err := f.s.DB().SqlDB.Query(`SELECT e.title, e.body, e.link FROM outpost_notifications n
			JOIN outpost_notify_events e ON e.id = n.event_id WHERE n.user_id = ? AND e.type = 'brief'`, f.a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out [][3]string
		for rows.Next() {
			var n [3]string
			if err := rows.Scan(&n[0], &n[1], &n[2]); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}
	if got := sent(); len(got) != 1 || got[0] != [3]string{"Your brief for " + at.In(kolkata).Format("2006-01-02"), want, "/me/brief"} {
		t.Fatalf("the briefs sent are %q, want one with %q", got, want)
	}
	f.clock.Advance(3 * time.Hour)
	f.s.Brief().RunOnce(f.ctx())
	if n := len(sent()); n != 1 {
		t.Fatalf("%d briefs the same local day, want 1", n)
	}
	f.clock.Set(at)

	// On demand, over the 24 hours before now.
	res := f.do(t, f.a, http.MethodGet, "/api/v1/me/brief", nil)
	if res.Status != http.StatusOK {
		t.Fatalf("GET /me/brief: %d %s", res.Status, res.Body)
	}
	var v briefView
	res.JSON(t, &v)
	if v.Text != want {
		t.Fatalf("the brief's text is %q, want %q", v.Text, want)
	}
	if v.To != at.UTC().Format("2006-01-02T15:04:05.000Z") || v.From != at.Add(-24*time.Hour).UTC().Format("2006-01-02T15:04:05.000Z") {
		t.Fatalf("the window is %s to %s", v.From, v.To)
	}
	if len(v.Finished) != 5 || v.Finished[0].Kind != "task" || v.Finished[0].Number != task || v.Finished[0].What != "3 turns finished" ||
		v.Finished[1].Kind != "item" || v.Finished[1].Number != five || v.Finished[1].What != "done" {
		t.Fatalf("finished is %+v", v.Finished)
	}
	if len(v.Waiting) != 2 || v.Waiting[0].ID != d || v.Waiting[0].Type != "decision" || v.Waiting[0].Title != "Pick one" ||
		v.Waiting[1].ID != r || v.Waiting[1].Type != "request" || v.Waiting[1].Title != "Go on?" {
		t.Fatalf("waiting is %+v", v.Waiting)
	}
	if v.Spent.InputTokens != 1800 || v.Spent.OutputTokens != 345 || len(v.Spent.By) != 2 ||
		v.Spent.By[0].Kind != "task" || v.Spent.By[0].Ref != task || v.Spent.By[0].Tokens != 1800 ||
		v.Spent.By[1].Kind != "item" || v.Spent.By[1].Ref != five || v.Spent.By[1].Tokens != 345 {
		t.Fatalf("spent is %+v", v.Spent)
	}

	// b's own task finished one turn; b's turn on a's task counts as b's
	// spending. The Admin has nothing.
	res = f.do(t, f.b, http.MethodGet, "/api/v1/me/brief", nil)
	res.JSON(t, &v)
	if want := fmt.Sprintf("Finished:\ntask %d: 1 turn finished\nNeeds you: 0\nSpent: 100 tokens", bTask); v.Text != want {
		t.Fatalf("b's brief is %q, want %q", v.Text, want)
	}
	res = f.do(t, f.admin, http.MethodGet, "/api/v1/me/brief", nil)
	res.JSON(t, &v)
	if v.Text != "Finished:\nnothing\nNeeds you: 0\nSpent: 0 tokens" {
		t.Fatalf("the Admin's brief is %q", v.Text)
	}
}
