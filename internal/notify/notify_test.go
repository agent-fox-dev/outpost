package notify_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/events/eventstest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// syncBuffer is a log buffer safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fixture is a server with members ada (A, the owner of task 1) and bob
// (B), its clock and log, and task 1's session token.
type fixture struct {
	*servertest.Sessions
	clock *servertest.Clock
	log   *syncBuffer
	tok   string
}

func newFixture(t *testing.T, opts ...func(*server.Options)) *fixture {
	t.Helper()
	clk := servertest.NewClock()
	log := &syncBuffer{}
	s := servertest.NewSessions(t, servertest.WithClock(clk), servertest.WithLogger(slog.New(slog.NewTextHandler(log, nil))),
		servertest.WithOptions(func(o *server.Options) {
			o.NotifyTick = 50 * time.Millisecond
			o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
			for _, fn := range opts {
				fn(o)
			}
		}))
	f := &fixture{Sessions: s, clock: clk, log: log}
	s.CreateTask(t, s.A.Key, "hello")
	s.WaitState(t, 1, "idle")
	path := filepath.Join(s.Local.VolumeDir("outpost-task-1"), "home", ".outpost", "token")
	eventually(t, "the session token", func() bool {
		b, _ := os.ReadFile(path)
		f.tok = strings.TrimSpace(string(b))
		return f.tok != ""
	})
	return f
}

// eventually polls cond every 20 ms for up to 20 s.
func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ctx is a context with the server's clock.
func (f *fixture) ctx() context.Context { return clock.With(context.Background(), f.clock.Now) }

// tx runs fn in a transaction committed through events.Commit.
func (f *fixture) tx(t testing.TB, fn func(ctx context.Context, tx *sql.Tx) error) {
	t.Helper()
	ctx := tasks.WithRunner(f.ctx(), f.Tasks())
	if err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error { return fn(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
}

// decide creates a decision.
func (f *fixture) decide(t testing.TB, n decisions.New) decisions.Decision {
	t.Helper()
	var d decisions.Decision
	f.tx(t, func(ctx context.Context, tx *sql.Tx) (err error) {
		d, err = decisions.Create(ctx, tx, n)
		return err
	})
	return d
}

// settings patches the member's notification settings.
func (f *fixture) settings(t testing.TB, key string, body any) map[string]any {
	t.Helper()
	r := f.Do(t, http.MethodPatch, "/api/v1/me/notifications", key, body)
	if r.Status != http.StatusOK {
		t.Fatalf("PATCH /me/notifications %v: status %d: %s", body, r.Status, r.Body)
	}
	var v map[string]any
	r.JSON(t, &v)
	return v
}

// note is a stored notification.
type note struct {
	ID, Type, User, Title, Body, Link string
}

// notes are the stored notifications, oldest first.
func (f *fixture) notes(t testing.TB) []note {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT n.id, e.type, n.user_id, e.title, e.body, e.link FROM outpost_notifications n
		JOIN outpost_notify_events e ON e.id = n.event_id ORDER BY n.created_at, n.rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []note
	for rows.Next() {
		var n note
		if err := rows.Scan(&n.ID, &n.Type, &n.User, &n.Title, &n.Body, &n.Link); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func (f *fixture) count(t testing.TB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.DB().SqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// receiver is a webhook receiver recording what it is sent.
type receiver struct {
	*httptest.Server
	mu    sync.Mutex
	posts []post
	// answer answers the attempt numbered from 1, by default 200.
	answer func(n int, w http.ResponseWriter)
	clock  *servertest.Clock
}

type post struct {
	At          time.Time // the server's clock
	ContentType string
	Signature   string
	Body        []byte
}

func newReceiver(t testing.TB, clk *servertest.Clock) *receiver {
	rc := &receiver{clock: clk}
	rc.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.posts = append(rc.posts, post{At: rc.clock.Now(), ContentType: r.Header.Get("Content-Type"),
			Signature: r.Header.Get("X-Outpost-Signature"), Body: body})
		n, answer := len(rc.posts), rc.answer
		rc.mu.Unlock()
		if answer != nil {
			answer(n, w)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(rc.Server.Close)
	return rc
}

func (rc *receiver) got() []post {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]post(nil), rc.posts...)
}

// streamed reads the notification events of a member's stream until it
// has n or a second passes without one.
func streamed(t testing.TB, c *eventstest.Client, n int) []eventstest.Payload {
	t.Helper()
	var out []eventstest.Payload
	for len(out) < n {
		e, ok := c.Next(5 * time.Second)
		if !ok {
			break
		}
		if p := e.Decode(t); strings.HasPrefix(p.Type, "notification.") {
			out = append(out, p)
		}
	}
	return out
}

func TestNotify_Events(t *testing.T) {
	f := newFixture(t)
	members := []string{f.Admin.ID, f.A.ID, f.B.ID}
	streams := map[string]*eventstest.Client{}
	for id, key := range map[string]string{f.Admin.ID: f.Admin.Key, f.A.ID: f.A.Key, f.B.ID: f.B.Key} {
		streams[id] = eventstest.Open(t, f.URL, key, eventstest.Options{})
	}
	rc := newReceiver(t, f.clock)
	f.settings(t, f.A.Key, map[string]any{"browser": map[string]any{"decision": false},
		"webhook": map[string]any{"url": rc.URL, "types": []string{"decision"}}})

	var want []note
	// expect checks the notifications the step added.
	expect := func(step string, added ...note) {
		t.Helper()
		want = append(want, added...)
		got := f.notes(t)
		if len(got) != len(want) {
			t.Fatalf("%s: %d notifications %+v, want %d %+v", step, len(got), got, len(want), want)
		}
		for i := range want {
			g := got[i]
			g.ID = ""
			if g != want[i] {
				t.Fatalf("%s: notification %d is %+v, want %+v", step, i, g, want[i])
			}
		}
	}
	every := func(typ, title, body, link string) []note {
		var out []note
		// Every member is told, in the order of their ids.
		for _, m := range slices.Sorted(slices.Values(members)) {
			out = append(out, note{Type: typ, User: m, Title: title, Body: body, Link: link})
		}
		return out
	}

	// A request to A; A's webhook takes only decisions.
	if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "question", "question": "Q1?"}); r.Status != 201 {
		t.Fatalf("asking: status %d", r.Status)
	}
	expect("a request to A", note{Type: "request", User: f.A.ID, Title: "Task 1 asks you", Body: "Q1?", Link: "/tasks/1"})
	if err := f.Notify().RunOnce(f.ctx()); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_deliveries WHERE target = 'webhook'`); n != 0 || len(rc.got()) != 0 {
		t.Fatalf("a request queued %d webhook deliveries and POSTed %d", n, len(rc.got()))
	}
	// A refused request.
	if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "poll", "question": "Q?"}); r.Status != 400 {
		t.Fatalf("a poll: status %d", r.Status)
	}
	expect("a refused request")

	// Decisions to B, and to A, whose browser is off for decisions.
	long := strings.Repeat("b", 600)
	toB := f.decide(t, decisions.New{Kind: "approval", TaskNumber: 1, Title: "Approve", Body: long, To: f.B.ID})
	expect("a decision to B", note{Type: "decision", User: f.B.ID, Title: "Decision: Approve", Body: long[:500], Link: "/decisions/" + toB.ID})
	toA := f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Plan"})
	expect("a decision to A", note{Type: "decision", User: f.A.ID, Title: "Decision: Plan", Body: "", Link: "/decisions/" + toA.ID})
	eventually(t, "the decision's webhook delivery", func() bool { return len(rc.got()) == 1 })

	// A request of A's task addressed to B, answered by B.
	var toBob asks.Ask
	f.tx(t, func(ctx context.Context, tx *sql.Tx) (err error) {
		toBob, err = asks.CreateRequest(ctx, tx, asks.RequestSpec{TaskNumber: 1, Kind: "question", Question: "Bob?", To: f.B.ID, Source: "test"})
		return err
	})
	expect("a request to B", note{Type: "request", User: f.B.ID, Title: "Task 1 asks you", Body: "Bob?", Link: "/tasks/1"})
	if r := f.Do(t, http.MethodPost, "/api/v1/requests/"+toBob.ID+"/answer", f.B.Key, map[string]any{"answer": "yes, ada"}); r.Status != 200 {
		t.Fatalf("bob answering: status %d %s", r.Status, r.Body)
	}
	expect("B answering", note{Type: "answer", User: f.A.ID, Title: "bob answered on task 1", Body: "yes, ada", Link: "/tasks/1"})

	// B refused on A's request; A answering on A's own task.
	var mine struct {
		ID string `json:"id"`
	}
	f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "question", "question": "Mine?"}).JSON(t, &mine)
	expect("another request to A", note{Type: "request", User: f.A.ID, Title: "Task 1 asks you", Body: "Mine?", Link: "/tasks/1"})
	if r := f.Do(t, http.MethodPost, "/api/v1/requests/"+mine.ID+"/answer", f.B.Key, map[string]any{"answer": "x"}); r.Status != 403 {
		t.Fatalf("bob answering ada's request: status %d", r.Status)
	}
	expect("a refused answer")
	if r := f.Do(t, http.MethodPost, "/api/v1/requests/"+mine.ID+"/answer", f.A.Key, map[string]any{"answer": "mine"}); r.Status != 200 {
		t.Fatalf("ada answering: status %d", r.Status)
	}
	expect("A answering on A's own task")
	f.WaitState(t, 1, "idle")

	// The workspace turning red, staying red, then held.
	f.TurnWorkspaceRed(t)
	var reason, wsID string
	if err := f.DB().SqlDB.QueryRow(`SELECT id, state_reason FROM outpost_workspaces WHERE name = ?`, f.Workspace).Scan(&wsID, &reason); err != nil {
		t.Fatal(err)
	}
	expect("red", every("workspace_red", "Workspace app is red", reason, "/workspaces/app")...)
	f.TurnWorkspaceRed(t)
	expect("still red")
	f.tx(t, func(ctx context.Context, tx *sql.Tx) error {
		return workspaces.SetState(ctx, tx, wsID, "held", "the policy is weak")
	})
	expect("held", every("workspace_held", "Workspace app is held", "the policy is weak", "/workspaces/app")...)
	f.TurnWorkspaceGreen(t)

	// A check-in whose turn fails; then an ordinary failing turn.
	if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/checkins", f.tok, map[string]any{"in_minutes": 1, "note": "fail"}); r.Status != 201 {
		t.Fatalf("scheduling a check-in: status %d %s", r.Status, r.Body)
	}
	f.clock.Advance(2 * time.Minute)
	if err := f.Tasks().RunCheckins(tasks.WithRunner(f.ctx(), f.Tasks())); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the check-in's notification", func() bool { return len(f.notes(t)) == len(want)+1 })
	expect("a failed check-in", note{Type: "checkin_failed", User: f.A.ID, Title: "Check-in failed on task 1", Body: "fail", Link: "/tasks/1"})
	f.WaitState(t, 1, "idle")
	f.SendMessage(t, f.A.Key, 1, "fail", "")
	f.WaitState(t, 1, "idle")
	time.Sleep(200 * time.Millisecond)
	expect("an ordinary failing turn")

	// With A's webhook taking requests, a request is POSTed; its event
	// has browser true.
	f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"types": []string{"request"}}})
	before := len(rc.got())
	f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "question", "question": "Hook?"})
	expect("a hooked request", note{Type: "request", User: f.A.ID, Title: "Task 1 asks you", Body: "Hook?", Link: "/tasks/1"})
	eventually(t, "the request's webhook delivery", func() bool { return len(rc.got()) == before+1 })

	// Each stream received its member's notifications alone, in order.
	all := f.notes(t)
	for _, m := range members {
		var mine []note
		for _, n := range all {
			if n.User == m {
				mine = append(mine, n)
			}
		}
		got := streamed(t, streams[m], len(mine))
		if len(got) != len(mine) {
			t.Fatalf("member %s streamed %d notifications, want %d", m, len(got), len(mine))
		}
		for i, p := range got {
			n := mine[i]
			wantBrowser := !(m == f.A.ID && n.Type == "decision")
			if p.Type != "notification."+n.Type || p.Data["id"] != n.ID || p.Data["type"] != n.Type || p.Data["title"] != n.Title ||
				p.Data["body"] != n.Body || p.Data["link"] != n.Link || p.Data["browser"] != wantBrowser {
				t.Fatalf("member %s's event %d is %+v, want %+v with browser %v", m, i, p, n, wantBrowser)
			}
		}
		if e, ok := streams[m].Next(300 * time.Millisecond); ok && strings.HasPrefix(e.Decode(t).Type, "notification.") {
			t.Fatalf("member %s streamed another notification: %+v", m, e.Decode(t))
		}
	}
	// The decision POSTed is A's, as JSON.
	var sent map[string]any
	if err := json.Unmarshal(rc.got()[0].Body, &sent); err != nil || sent["type"] != "decision" || sent["link"] != "/decisions/"+toA.ID {
		t.Fatalf("the first POST is %s (%v)", rc.got()[0].Body, err)
	}
}

func TestNotify_EventsNeedTasksRead(t *testing.T) {
	f := newFixture(t)
	noTasks := eventstest.Open(t, f.URL, f.CreatePAT(t, f.A.Key, servertest.ScopesBut("tasks:read")...), eventstest.Options{})
	full := eventstest.Open(t, f.URL, f.A.Key, eventstest.Options{})

	// A request and a decision to A, carrying a task's question and a
	// decision's title and body, then the workspace turning red.
	if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "question", "question": "Secret?"}); r.Status != 201 {
		t.Fatalf("asking: status %d", r.Status)
	}
	f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Plan", Body: "the plan"})
	f.TurnWorkspaceRed(t)

	// A credential with tasks:read streams each notification.
	var types []string
	for _, p := range streamed(t, full, 3) {
		types = append(types, p.Type)
	}
	if want := []string{"notification.request", "notification.decision", "notification.workspace_red"}; !slices.Equal(types, want) {
		t.Fatalf("a credential with tasks:read streamed %v, want %v", types, want)
	}

	// One without it streams the workspace's state and no notification.
	sawState := false
	for {
		e, ok := noTasks.Next(time.Second)
		if !ok {
			break
		}
		p := e.Decode(t)
		if strings.HasPrefix(p.Type, "notification.") {
			t.Fatalf("a credential without tasks:read streamed %s: %v", p.Type, p.Data)
		}
		sawState = sawState || p.Type == events.WorkspaceState
	}
	if !sawState {
		t.Fatal("a credential without tasks:read streamed no workspace.state event")
	}
}
