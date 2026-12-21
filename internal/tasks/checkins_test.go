package tasks_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// checkin is a check-in as the API answers it.
type checkin struct {
	ID           int64   `json:"id"`
	NextAt       string  `json:"next_at"`
	EveryMinutes *int    `json:"every_minutes"`
	Until        *string `json:"until"`
	Note         string  `json:"note"`
	State        string  `json:"state"`
	CreatedAt    string  `json:"created_at"`
}

// at parses a time of the API.
func at(t *testing.T, v string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		t.Fatalf("the time %q: %v", v, err)
	}
	return tm
}

// rfc is a time as a request gives it.
func rfc(tm time.Time) string { return tm.UTC().Format(time.RFC3339Nano) }

// schedule posts the check-in body for task n with the member's key.
func (f *fixture) schedule(t *testing.T, n int64, body map[string]any) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, taskPath(n, "checkins"), f.memberKey, body)
}

// scheduled posts the check-in and answers it, failing the test on
// anything but 201.
func (f *fixture) scheduled(t *testing.T, n int64, body map[string]any) checkin {
	t.Helper()
	r := f.schedule(t, n, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("scheduling %v: status %d: %s", body, r.Status, r.Body)
	}
	var c checkin
	r.JSON(t, &c)
	return c
}

// checkins lists task n's check-ins, every state with all.
func (f *fixture) checkins(t *testing.T, n int64, all bool) []checkin {
	t.Helper()
	path := taskPath(n, "checkins")
	if all {
		path += "?all=true"
	}
	r := f.s.Do(t, http.MethodGet, path, f.memberKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("listing the check-ins: status %d: %s", r.Status, r.Body)
	}
	var l struct {
		Checkins []checkin `json:"checkins"`
	}
	r.JSON(t, &l)
	return l.Checkins
}

// countCheckins counts the stored check-ins.
func (f *fixture) countCheckins(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_checkins`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// storedCheckin reads check-in id's state and next time from the
// database.
func (f *fixture) storedCheckin(t *testing.T, id int64) (state string, next time.Time) {
	t.Helper()
	var v string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT state, next_at FROM outpost_checkins WHERE id = ?`, id).Scan(&state, &v); err != nil {
		t.Fatal(err)
	}
	tm, err := time.Parse(audit.TimeLayout, v)
	if err != nil {
		t.Fatal(err)
	}
	return state, tm
}

// runCheckins delivers the due check-ins once.
func (f *fixture) runCheckins(t *testing.T) {
	t.Helper()
	if err := f.s.Tasks().RunCheckins(f.runCtx()); err != nil {
		t.Fatalf("delivering the check-ins: %v", err)
	}
}

// mcpResult is a tools/call result.
type mcpResult struct {
	Text    string
	IsError bool
}

// callTool calls the MCP tool with the credential.
func (f *fixture) callTool(t *testing.T, credential, name string, args map[string]any) mcpResult {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	r := f.s.DoRaw(t, http.MethodPost, "/api/v1/mcp", credential, body)
	var a struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if r.Status != http.StatusOK || json.Unmarshal(r.Body, &a) != nil || a.Error != nil || len(a.Result.Content) != 1 {
		t.Fatalf("tools/call %s: status %d: %s", name, r.Status, r.Body)
	}
	return mcpResult{Text: a.Result.Content[0].Text, IsError: a.Result.IsError}
}

// toolsList answers the MCP tools with their input schemas.
func (f *fixture) toolsList(t *testing.T, credential string) map[string]map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	r := f.s.DoRaw(t, http.MethodPost, "/api/v1/mcp", credential, body)
	var a struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if r.Status != http.StatusOK || json.Unmarshal(r.Body, &a) != nil {
		t.Fatalf("tools/list: status %d: %s", r.Status, r.Body)
	}
	out := map[string]map[string]any{}
	for _, tl := range a.Result.Tools {
		out[tl.Name] = tl.InputSchema
	}
	return out
}

func TestCheckins_Schedule(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	now := clock.Now()
	week := now.Add(7 * 24 * time.Hour)

	r := f.schedule(t, n, map[string]any{"in_minutes": 30, "note": "look"})
	if r.Status != http.StatusCreated {
		t.Fatalf("scheduling: status %d: %s", r.Status, r.Body)
	}
	var fields map[string]any
	r.JSON(t, &fields)
	if got := sortedKeys(fields); !slices.Equal(got, []string{"created_at", "every_minutes", "id", "next_at", "note", "state", "until"}) {
		t.Fatalf("a check-in has the fields %v", got)
	}
	var c1 checkin
	r.JSON(t, &c1)
	if !at(t, c1.NextAt).Equal(now.Add(30*time.Minute)) || c1.EveryMinutes != nil || c1.Until != nil ||
		c1.Note != "look" || c1.State != "scheduled" || !at(t, c1.CreatedAt).Equal(now) {
		t.Fatalf("the check-in in 30 minutes is %+v", c1)
	}
	c2 := f.scheduled(t, n, map[string]any{"at": rfc(week), "note": "week"})
	if !at(t, c2.NextAt).Equal(week) {
		t.Fatalf("the check-in at %v is due %s", week, c2.NextAt)
	}
	c3 := f.scheduled(t, n, map[string]any{"in_minutes": 10, "every_minutes": 5, "until": rfc(week), "note": "poll"})
	if c3.EveryMinutes == nil || *c3.EveryMinutes != 5 || c3.Until == nil || !at(t, *c3.Until).Equal(week) {
		t.Fatalf("the repeating check-in is %+v", c3)
	}
	c4 := f.scheduled(t, n, map[string]any{"in_minutes": 10, "every_minutes": 15, "note": "default"})
	if c4.Until == nil || !at(t, *c4.Until).Equal(week) {
		t.Fatalf("a repeating check-in without until has until %v, want 7 days after its creation", c4.Until)
	}
	var ids []int64
	for _, c := range f.checkins(t, n, false) {
		ids = append(ids, c.ID)
	}
	if want := []int64{c3.ID, c4.ID, c1.ID, c2.ID}; !slices.Equal(ids, want) {
		t.Fatalf("the check-ins are listed %v, want %v, by next_at then id", ids, want)
	}

	tok := f.sessionToken(t, n)
	res := f.callTool(t, tok, "schedule_checkin", map[string]any{"number": n, "in_minutes": 30, "note": "agent"})
	var c5 checkin
	if res.IsError || json.Unmarshal([]byte(res.Text), &c5) != nil || c5.Note != "agent" || c5.State != "scheduled" ||
		!at(t, c5.NextAt).Equal(now.Add(30*time.Minute)) {
		t.Fatalf("schedule_checkin answered %+v", res)
	}
}

func TestCheckins_Limits(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	now := clock.Now()
	day := 24 * time.Hour
	long := strings.Repeat("é", 2001)
	cases := []struct {
		body map[string]any
		want string // "" for 201
	}{
		{map[string]any{"at": rfc(now.Add(7*day + time.Minute)), "note": "n"}, "a check-in can be at most 7 days ahead"},
		{map[string]any{"at": rfc(now.Add(7 * day)), "note": "n"}, ""},
		{map[string]any{"at": rfc(now.Add(-time.Minute)), "note": "n"}, "a check-in must be in the future"},
		{map[string]any{"in_minutes": 10, "every_minutes": 4, "note": "n"}, "a check-in can repeat at most every 5 minutes"},
		{map[string]any{"in_minutes": 10, "every_minutes": 5, "note": "n"}, ""},
		{map[string]any{"in_minutes": 10, "every_minutes": 5, "until": rfc(now.Add(7*day + time.Minute)), "note": "n"}, "a check-in can repeat for at most 7 days"},
		{map[string]any{"at": rfc(now.Add(time.Hour)), "in_minutes": 10, "note": "n"}, "give either at or in_minutes"},
		{map[string]any{"note": "n"}, "give either at or in_minutes"},
		{map[string]any{"in_minutes": 10, "note": ""}, "note must be 1 to 2000 characters"},
		{map[string]any{"in_minutes": 10, "note": long}, "note must be 1 to 2000 characters"},
		{map[string]any{"in_minutes": 10, "note": long[:len(long)-len("é")]}, ""},
		{map[string]any{"at": rfc(now.Add(6 * day)), "note": "n"}, ""},
		{map[string]any{"in_minutes": 8 * 24 * 60, "note": "n"}, "a check-in can be at most 7 days ahead"},
		{map[string]any{"in_minutes": 10080, "note": "n"}, ""},
		{map[string]any{"in_minutes": 10081, "note": "n"}, "a check-in can be at most 7 days ahead"},
		{map[string]any{"in_minutes": 10, "until": rfc(now.Add(day)), "note": "n"}, "until applies to a repeating check-in"},
		{map[string]any{"in_minutes": 60, "every_minutes": 5, "until": rfc(now.Add(30 * time.Minute)), "note": "n"}, "until must be after the first time"},
		{map[string]any{"in_minutes": 0, "note": "n"}, "in_minutes must be at least 1"},
		{map[string]any{"at": rfc(now.Add(-time.Hour)), "in_minutes": 10, "note": "n"}, "give either at or in_minutes"},
		{map[string]any{"in_minutes": 1, "note": "n"}, ""},
	}
	for _, tc := range cases {
		before := f.countCheckins(t)
		r := f.schedule(t, n, tc.body)
		switch {
		case tc.want == "" && r.Status != http.StatusCreated:
			t.Fatalf("%v: status %d: %s, want 201", tc.body, r.Status, r.Body)
		case tc.want != "" && (r.Status != http.StatusBadRequest || r.ErrorMessage() != tc.want):
			t.Fatalf("%v: status %d %q, want 400 %q", tc.body, r.Status, r.ErrorMessage(), tc.want)
		case tc.want != "" && f.countCheckins(t) != before:
			t.Fatalf("%v was refused and stored", tc.body)
		}
	}

	f.archived(t, n)
	before := f.countCheckins(t)
	r := f.schedule(t, n, map[string]any{"in_minutes": 10, "note": "n"})
	if r.Status != http.StatusConflict || r.ErrorMessage() != "task is archived" || f.countCheckins(t) != before {
		t.Fatalf("a check-in for an archived task: status %d %q, want 409 task is archived and nothing stored", r.Status, r.ErrorMessage())
	}
}

// checkinTurns are the messages "Check-in: ..." the fake agent received
// for task n.
func (f *fixture) checkinTurns(t *testing.T, n int64) []string {
	t.Helper()
	var out []string
	for _, m := range texts(f.received(t, n)) {
		if strings.HasPrefix(m, "Check-in: ") {
			out = append(out, m)
		}
	}
	return out
}

func TestCheckins_Due(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	f.putToSleep(t, clock, n)
	t0 := clock.Now()
	look := f.scheduled(t, n, map[string]any{"in_minutes": 10, "note": "look"})
	poll := f.scheduled(t, n, map[string]any{"in_minutes": 10, "every_minutes": 5, "until": rfc(t0.Add(20 * time.Minute)), "note": "poll"})

	clock.Set(t0.Add(10*time.Minute - time.Second))
	f.runCheckins(t)
	f.wantState(t, n, "asleep", "before its check-ins fell due")
	clock.Set(t0.Add(10 * time.Minute))
	f.runCheckins(t)
	eventually(t, "both check-ins delivered", func() bool {
		return len(f.checkinTurns(t, n)) == 2 && f.state(t, n) == "idle"
	})
	if got := f.checkinTurns(t, n); !slices.Equal(got, []string{"Check-in: look", "Check-in: poll"}) {
		t.Fatalf("the agent received %q", got)
	}
	events := f.storedEvents(t, n)
	for _, text := range []string{"Check-in: look", "Check-in: poll"} {
		if u := userEvent(t, events, text); u.Author == nil || *u.Author != "outpost" {
			t.Fatalf("%q is by %v, want outpost", text, u.Author)
		}
	}
	if indexOf(events, "notice", "woken by a check-in") < 0 {
		t.Fatalf("no notice %q: %v", "woken by a check-in", noticesOf(events))
	}
	if run := f.lastAgentRun(t, n); !slices.Contains(run.Args, "--resume") {
		t.Fatalf("the woken agent ran %q, want it to resume its conversation", run.Args)
	}
	if state, _ := f.storedCheckin(t, look.ID); state != "done" {
		t.Fatalf("the single check-in is %s after its time, want done", state)
	}
	if state, next := f.storedCheckin(t, poll.ID); state != "scheduled" || !next.Equal(t0.Add(15*time.Minute)) {
		t.Fatalf("the repeating check-in is %s, next %v, want scheduled at %v", state, next, t0.Add(15*time.Minute))
	}

	// Awake and idle, a due check-in is a turn at once.
	clock.Set(t0.Add(15 * time.Minute))
	f.runCheckins(t)
	eventually(t, "the third delivery", func() bool { return len(f.checkinTurns(t, n)) == 3 && f.state(t, n) == "idle" })
	clock.Set(t0.Add(20 * time.Minute))
	f.runCheckins(t)
	eventually(t, "the delivery at until", func() bool { return len(f.checkinTurns(t, n)) == 4 && f.state(t, n) == "idle" })
	if state, _ := f.storedCheckin(t, poll.ID); state != "done" {
		t.Fatalf("the repeating check-in is %s after until, want done", state)
	}
	clock.Set(t0.Add(30 * time.Minute))
	f.runCheckins(t)
	time.Sleep(200 * time.Millisecond)
	if got := len(f.checkinTurns(t, n)); got != 4 {
		t.Fatalf("%d check-in turns after until, want 4", got)
	}

	// Working, a due check-in waits for the turn's result.
	f.sendMessage(t, n, "sleep 2", "")
	f.waitState(t, n, "working")
	work := f.scheduled(t, n, map[string]any{"in_minutes": 1, "note": "while working"})
	clock.Set(t0.Add(31 * time.Minute))
	f.runCheckins(t)
	if state, _ := f.storedCheckin(t, work.ID); state != "done" {
		t.Fatalf("the check-in due while working is %s, want done", state)
	}
	if got := f.queue(t, n); len(got) != 1 || got[0].Text != "Check-in: while working" || got[0].Author != "outpost" {
		t.Fatalf("the queue of the working task holds %+v, want the check-in by outpost", got)
	}
	eventually(t, "the check-in after the turn", func() bool {
		return slices.Contains(f.checkinTurns(t, n), "Check-in: while working") && f.state(t, n) == "idle"
	})
	received := texts(f.received(t, n))
	if i, j := slices.Index(received, "sleep 2"), slices.Index(received, "Check-in: while working"); i < 0 || j != i+1 {
		t.Fatalf("the agent received %q, want the check-in right after the working turn", received)
	}
}

func TestCheckins_Cancel(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	t0 := clock.Now()
	a := f.scheduled(t, n, map[string]any{"in_minutes": 10, "note": "a"})
	b := f.scheduled(t, n, map[string]any{"in_minutes": 20, "every_minutes": 5, "note": "b"})
	if r := f.s.Do(t, http.MethodDelete, taskPath(n, "checkins", fmt.Sprint(a.ID)), f.memberKey, nil); r.Status != http.StatusNoContent {
		t.Fatalf("cancelling: status %d: %s", r.Status, r.Body)
	}
	if res := f.callTool(t, f.sessionToken(t, n), "cancel_checkin", map[string]any{"number": n, "id": b.ID}); res.IsError {
		t.Fatalf("cancel_checkin: %s", res.Text)
	}
	clock.Set(t0.Add(time.Hour))
	f.runCheckins(t)
	time.Sleep(200 * time.Millisecond)
	if got := f.checkinTurns(t, n); len(got) != 0 {
		t.Fatalf("cancelled check-ins were delivered: %q", got)
	}
	all := f.checkins(t, n, true)
	if len(all) != 2 || all[0].State != "cancelled" || all[1].State != "cancelled" {
		t.Fatalf("every check-in: %+v, want both cancelled", all)
	}
	if got := f.checkins(t, n, false); len(got) != 0 {
		t.Fatalf("the scheduled check-ins: %+v, want none", got)
	}
	r := f.s.Do(t, http.MethodDelete, taskPath(n, "checkins", "99999"), f.memberKey, nil)
	if r.Status != http.StatusNotFound || r.ErrorMessage() != "check-in not found" {
		t.Fatalf("an unknown check-in: status %d %q, want 404 check-in not found", r.Status, r.ErrorMessage())
	}

	// Sleeping keeps a task's check-ins, archiving cancels them; a
	// check-in belongs to its task alone.
	n2 := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n2, "idle")
	c := f.scheduled(t, n2, map[string]any{"in_minutes": 600, "note": "kept"})
	r = f.s.Do(t, http.MethodDelete, taskPath(n, "checkins", fmt.Sprint(c.ID)), f.memberKey, nil)
	if r.Status != http.StatusNotFound || r.ErrorMessage() != "check-in not found" {
		t.Fatalf("another task's check-in: status %d %q, want 404 check-in not found", r.Status, r.ErrorMessage())
	}
	f.putToSleep(t, clock, n2)
	if state, _ := f.storedCheckin(t, c.ID); state != "scheduled" {
		t.Fatalf("the check-in of an asleep task is %s, want scheduled", state)
	}
	f.archived(t, n2)
	if state, _ := f.storedCheckin(t, c.ID); state != "cancelled" {
		t.Fatalf("the check-in of an archived task is %s, want cancelled", state)
	}
}

func TestCheckins_MissedWhileDown(t *testing.T) {
	t.Parallel()
	configDir, dataDir := t.TempDir(), t.TempDir()
	clock := servertest.NewClock()
	f, _ := newClockFixture(t, servertest.WithDirs(configDir, dataDir), servertest.WithClock(clock))
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	t0 := clock.Now()
	once := f.scheduled(t, n, map[string]any{"in_minutes": 5, "note": "once"})
	every := f.scheduled(t, n, map[string]any{"in_minutes": 5, "every_minutes": 5, "until": rfc(t0.Add(time.Hour)), "note": "every"})

	clock.Set(t0.Add(22 * time.Minute))
	restarted := time.Now()
	g := f.restart(t, configDir, dataDir, servertest.WithClock(clock), servertest.WithOptions(func(o *server.Options) {
		o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
	}))
	// The start does not wait for the deliveries: each starts a turn, whose
	// session waits for the server to listen, which it does only once the
	// start has returned.
	if took := time.Since(restarted); took > 5*time.Second {
		t.Fatalf("the restart took %v: it waited for the missed check-ins' delivery", took.Round(time.Millisecond))
	}
	eventually(t, "the missed check-ins delivered", func() bool {
		return len(g.checkinTurns(t, n)) == 2 && g.state(t, n) == "idle"
	})
	if got := g.checkinTurns(t, n); !slices.Equal(got, []string{"Check-in: once", "Check-in: every"}) {
		t.Fatalf("the agent received %q", got)
	}
	if state, _ := g.storedCheckin(t, once.ID); state != "done" {
		t.Fatalf("the missed single check-in is %s, want done", state)
	}
	if state, next := g.storedCheckin(t, every.ID); state != "scheduled" || !next.Equal(t0.Add(25*time.Minute)) {
		t.Fatalf("the missed repeating check-in is %s, next %v, want scheduled at %v", state, next, t0.Add(25*time.Minute))
	}
}

func TestCheckins_MCPTools(t *testing.T) {
	t.Parallel()
	f, _ := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	tok := f.sessionToken(t, n)
	tools := f.toolsList(t, tok)
	for _, name := range []string{"schedule_checkin", "list_checkins", "cancel_checkin"} {
		if tools[name] == nil {
			t.Fatalf("tools/list lacks %s", name)
		}
	}
	props, _ := tools["schedule_checkin"]["properties"].(map[string]any)
	for name, typ := range map[string]string{"number": "integer", "in_minutes": "integer", "every_minutes": "integer",
		"at": "string", "until": "string", "note": "string"} {
		p, _ := props[name].(map[string]any)
		if p["type"] != typ {
			t.Fatalf("schedule_checkin's %s is typed %v, want %s", name, p["type"], typ)
		}
	}
	f.scheduled(t, n, map[string]any{"in_minutes": 10, "note": "one"})
	res := f.callTool(t, tok, "list_checkins", map[string]any{"number": n})
	var listed struct {
		Checkins []checkin `json:"checkins"`
	}
	if res.IsError || json.Unmarshal([]byte(res.Text), &listed) != nil {
		t.Fatalf("list_checkins: %+v", res)
	}
	if rest := f.checkins(t, n, false); len(listed.Checkins) != 1 || listed.Checkins[0] != rest[0] {
		t.Fatalf("list_checkins answered %+v, the route %+v", listed.Checkins, rest)
	}
	other := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	res = f.callTool(t, tok, "schedule_checkin", map[string]any{"number": other, "in_minutes": 10, "note": "n"})
	if !res.IsError || !strings.Contains(res.Text, fmt.Sprintf("this token is limited to task %d", n)) {
		t.Fatalf("schedule_checkin for another task: %+v", res)
	}
}
