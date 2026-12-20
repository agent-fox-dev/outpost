package events_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/events/eventstest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// open opens the stream of the server for the credential.
func open(t testing.TB, s *servertest.Server, credential string, o eventstest.Options) *eventstest.Client {
	t.Helper()
	c := eventstest.Open(t, s.URL, credential, o)
	if c.Status != http.StatusOK {
		t.Fatalf("opening the stream: status %d: %s", c.Status, c.Body)
	}
	return c
}

// refused opens the stream and checks it is refused with the status and
// message, without an event.
func refused(t testing.TB, s *servertest.Server, credential string, o eventstest.Options, status int, msg string) {
	t.Helper()
	c := eventstest.Open(t, s.URL, credential, o)
	if c.Status != status || c.ErrorMessage() != msg {
		t.Fatalf("stream %+v: status %d %q, want %d %q (%s)", o, c.Status, c.ErrorMessage(), status, msg, c.Body)
	}
	if strings.Contains(string(c.Body), "event: ") {
		t.Fatalf("stream %+v: the refusal holds an event: %s", o, c.Body)
	}
}

// next reads the next event, failing the test when none comes within 5 s.
func next(t testing.TB, c *eventstest.Client) eventstest.Event {
	t.Helper()
	ev, ok := c.Next(5 * time.Second)
	if !ok {
		t.Fatal("no event within 5 s")
	}
	return ev
}

// until reads events until one passes stop, and answers every event read,
// that one last.
func until(t testing.TB, c *eventstest.Client, stop func(eventstest.Payload) bool) []eventstest.Payload {
	t.Helper()
	var out []eventstest.Payload
	for {
		p := next(t, c).Decode(t)
		out = append(out, p)
		if stop(p) {
			return out
		}
	}
}

// matches checks that the event is the stored one, its id, type and data.
func matches(t testing.TB, got eventstest.Event, want stored) {
	t.Helper()
	p := got.Decode(t)
	if got.ID != want.ID || got.Name != want.Type || p.ID != want.ID || p.Type != want.Type || p.At != want.At {
		t.Fatalf("event %d %s (data id %d, type %s, at %s), want %d %s at %s",
			got.ID, got.Name, p.ID, p.Type, p.At, want.ID, want.Type, want.At)
	}
	if fmt.Sprint(p.Data) != fmt.Sprint(want.Data) {
		t.Fatalf("event %d data %v, want %v", got.ID, p.Data, want.Data)
	}
	if want.TaskNumber.Valid && (p.TaskNumber == nil || *p.TaskNumber != want.TaskNumber.Int64) {
		t.Fatalf("event %d task_number %v, want %d", got.ID, p.TaskNumber, want.TaskNumber.Int64)
	}
	if want.WorkspaceID.Valid && (p.WorkspaceID == nil || *p.WorkspaceID != want.WorkspaceID.String) {
		t.Fatalf("event %d workspace_id %v, want %s", got.ID, p.WorkspaceID, want.WorkspaceID.String)
	}
}

// within checks that the event arrived within 1 s of the time its row
// records.
func within(t testing.TB, ev eventstest.Event) {
	t.Helper()
	p := ev.Decode(t)
	at, err := time.Parse(audit.TimeLayout, p.At)
	if err != nil {
		t.Fatalf("event %d: at %q: %v", ev.ID, p.At, err)
	}
	if late := ev.Arrived.Sub(at); late > time.Second {
		t.Fatalf("event %d %s arrived %v after its commit, want at most 1 s", ev.ID, p.Type, late)
	}
}

// drainTo reads events until the one of the id, failing on a later one.
func drainTo(t testing.TB, c *eventstest.Client, id int64) {
	t.Helper()
	for {
		ev := next(t, c)
		if ev.ID == id {
			return
		}
		if ev.ID > id {
			t.Fatalf("event %d came past %d", ev.ID, id)
		}
	}
}

func TestStream_ReplaysThenFollows(t *testing.T) {
	s := servertest.NewSessions(t)
	base := newest(t, s.Server)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	all := after(t, s.Server, base)
	if len(all) < 5 {
		t.Fatalf("%d events for a task's create and turn, want at least 5", len(all))
	}
	e := func(i int) stored { return all[i-1] }
	id := func(i int) string { return strconv.FormatInt(e(i).ID, 10) }

	c := open(t, s.Server, s.A.Key, eventstest.Options{LastEventID: id(2)})
	if ct := c.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type %q, want text/event-stream", ct)
	}
	for i := 3; i <= 5; i++ {
		matches(t, next(t, c), e(i))
	}

	// A message: its event comes with the next id, within 1 s.
	last := newest(t, s.Server)
	drainTo(t, c, last)
	s.SendMessage(t, s.A.Key, n, "say 1", "")
	ev := next(t, c)
	if ev.ID != last+1 || ev.Name != events.TaskMessage {
		t.Fatalf("after the message: event %d %s, want %d %s", ev.ID, ev.Name, last+1, events.TaskMessage)
	}
	within(t, ev)
	s.WaitState(t, n, "idle")

	// after in the query; the header winning over it.
	q := open(t, s.Server, s.A.Key, eventstest.Options{Query: "after=" + id(2)})
	for i := 3; i <= 5; i++ {
		matches(t, next(t, q), e(i))
	}
	both := open(t, s.Server, s.A.Key, eventstest.Options{LastEventID: id(4), Query: "after=" + id(1)})
	matches(t, next(t, both), e(5))

	// Neither: only events stored after the stream opened.
	fresh := open(t, s.Server, s.A.Key, eventstest.Options{})
	at := newest(t, s.Server)
	s.SendMessage(t, s.A.Key, n, "say 1", "")
	if ev := next(t, fresh); ev.ID != at+1 {
		t.Fatalf("a stream with no id: first event %d, want %d", ev.ID, at+1)
	}
	s.WaitState(t, n, "idle")
}

func TestStream_RejectsBadIds(t *testing.T) {
	ctx := context.Background()
	s := servertest.New(t)
	_, key := s.MakeMember(t, "ada")
	now := time.Now()
	for id := int64(1); id <= 6; id++ {
		at := now
		if id <= 3 {
			at = now.Add(-8 * 24 * time.Hour)
		}
		insertAt(t, s, id, at)
	}
	if err := events.Prune(ctx, s.DB(), now); err != nil {
		t.Fatal(err)
	}
	if got, _ := events.PrunedThrough(ctx, s.DB()); got != 3 {
		t.Fatalf("pruned through %d, want 3", got)
	}

	for _, tc := range []struct {
		o      eventstest.Options
		status int
		msg    string
		first  int64 // the first event of a stream; 0 for none
	}{
		{o: eventstest.Options{Query: "after=2"}, status: 410, msg: "event 2 is older than 7 days; reload"},
		{o: eventstest.Options{Query: "after=0"}, status: 410, msg: "event 0 is older than 7 days; reload"},
		{o: eventstest.Options{Query: "after=3"}, status: 200, first: 4},
		{o: eventstest.Options{Query: "after=4"}, status: 200, first: 5},
		{o: eventstest.Options{Query: "after=7"}, status: 400, msg: "unknown event id 7"},
		{o: eventstest.Options{Query: "after=6"}, status: 200},
		{o: eventstest.Options{Query: "after=x"}, status: 400, msg: "after must be an event id"},
		{o: eventstest.Options{LastEventID: "2"}, status: 410, msg: "event 2 is older than 7 days; reload"},
	} {
		if tc.status != 200 {
			refused(t, s, key, tc.o, tc.status, tc.msg)
			continue
		}
		c := open(t, s, key, tc.o)
		ev, ok := c.Next(300 * time.Millisecond)
		switch {
		case tc.first == 0 && ok:
			t.Fatalf("stream %+v: event %d, want none", tc.o, ev.ID)
		case tc.first != 0 && (!ok || ev.ID != tc.first):
			t.Fatalf("stream %+v: first event %d (%v), want %d", tc.o, ev.ID, ok, tc.first)
		}
		c.Close()
	}

	// Nothing pruned: 0 replays every event.
	s2 := servertest.New(t)
	_, key2 := s2.MakeMember(t, "ada")
	for id := int64(1); id <= 3; id++ {
		insertAt(t, s2, id, now)
	}
	c := open(t, s2, key2, eventstest.Options{Query: "after=0"})
	for id := int64(1); id <= 3; id++ {
		if ev := next(t, c); ev.ID != id {
			t.Fatalf("replay from 0: event %d, want %d", ev.ID, id)
		}
	}

	// Every event pruned: the newest id issued is the highest pruned.
	if err := events.Prune(ctx, s.DB(), now.Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := events.PrunedThrough(ctx, s.DB()); got != 6 || newest(t, s) != 0 {
		t.Fatalf("pruned through %d with newest %d, want 6 and an empty table", got, newest(t, s))
	}
	c = open(t, s, key, eventstest.Options{Query: "after=6"})
	c.Close()
	refused(t, s, key, eventstest.Options{Query: "after=7"}, 400, "unknown event id 7")
	none := open(t, s, key, eventstest.Options{})
	id := publishRaw(t, s, events.Workspace(events.WorkspaceState, "w", map[string]string{"workspace_id": "w"}))
	if ev := next(t, none); id != 7 || ev.ID != 7 {
		t.Fatalf("a stream with no id after every event was pruned: event %d (stored %d), want 7", ev.ID, id)
	}
}

func TestStream_Keepalive(t *testing.T) {
	if events.KeepaliveEvery != 15*time.Second {
		t.Fatalf("KeepaliveEvery %v, want 15 s", events.KeepaliveEvery)
	}
	s := servertest.New(t, servertest.WithOptions(func(o *server.Options) { o.EventKeepalive = 50 * time.Millisecond }))
	_, key := s.MakeMember(t, "ada")
	c := open(t, s, key, eventstest.Options{})
	keepalives := func() int {
		n := 0
		for _, line := range c.Comments() {
			if line == ": keepalive" {
				n++
			}
		}
		return n
	}
	// Three at 50 ms come in 150 ms; the bound leaves a loaded machine
	// room, and a stream that sent one alone never gets there.
	deadline := time.Now().Add(2 * time.Second)
	for keepalives() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := keepalives(); n < 3 {
		t.Fatalf("%d keepalive lines in 2 s (%q), want at least 3", n, c.Comments())
	}
	if ev, ok := c.Next(10 * time.Millisecond); ok {
		t.Fatalf("event %d on a quiet stream", ev.ID)
	}
	if got := servertest.New(t).Server().EventKeepalive(); got != events.KeepaliveEvery {
		t.Fatalf("the default keepalive %v, want %v", got, events.KeepaliveEvery)
	}
}

func TestStream_DropsASlowClient(t *testing.T) {
	ctx := context.Background()
	s := servertest.NewSessions(t)
	base := newest(t, s.Server)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	query := fmt.Sprintf("task=%d", n)
	c := open(t, s.Server, s.A.Key, eventstest.Options{LastEventID: strconv.FormatInt(base, 10), Query: query})
	e0 := next(t, c)
	got := []int64{e0.ID}

	// Transcript events of 4 KiB each, stored in one transaction.
	text := strings.Repeat("x", 4096)
	seq := 0
	store := func(k int) {
		t.Helper()
		err := events.WithTx(ctx, s.DB().SqlDB, func(tx *sql.Tx) error {
			for range k {
				seq++
				if _, err := events.Publish(ctx, tx, events.Task(events.TaskTranscript, n, s.A.ID, map[string]any{
					"seq": seq, "kind": "text", "author": nil, "data": map[string]string{"text": text},
				})); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	cursor := func() int64 {
		t.Helper()
		cs := events.CursorsOf(s.A.ID)
		if len(cs) != 1 {
			t.Fatalf("%d open streams of A, want 1", len(cs))
		}
		return cs[0]
	}
	filter := events.Filter{Task: n, TaskEvents: true}
	// Until exactly 1000 events follow the last one written, once the
	// server's writes stopped moving.
	for {
		cur := cursor()
		for {
			time.Sleep(300 * time.Millisecond)
			if again := cursor(); again != cur {
				cur = again
				continue
			}
			break
		}
		behind, err := events.CountVisible(ctx, s.DB(), s.A.ID, cur, filter, 1001)
		if err != nil {
			t.Fatal(err)
		}
		if behind > 1000 {
			t.Fatalf("%d events behind, past the limit", behind)
		}
		if behind == 1000 {
			break
		}
		store(1000 - behind)
	}
	time.Sleep(time.Second)
	if len(events.CursorsOf(s.A.ID)) != 1 {
		t.Fatal("a stream 1000 events behind was closed")
	}
	store(1)
	deadline := time.Now().Add(2 * time.Second)
	for len(events.CursorsOf(s.A.ID)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a stream 1001 events behind is still open after 2 s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The client reads what reached it, then reconnects with its last id.
	for {
		ev, ok := c.Next(5 * time.Second)
		if !ok {
			break
		}
		got = append(got, ev.ID)
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("the closed stream did not end at the client")
	}
	last := newest(t, s.Server)
	again := open(t, s.Server, s.A.Key, eventstest.Options{LastEventID: strconv.FormatInt(c.LastID(), 10), Query: query})
	for got[len(got)-1] != last {
		got = append(got, next(t, again).ID)
	}
	var want []int64
	for _, e := range after(t, s.Server, e0.ID-1) {
		if e.TaskNumber.Int64 == n {
			want = append(want, e.ID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%d events received across the reconnect, want %d with none missing or repeated", len(got), len(want))
	}
}

func TestStream_ScopesAndFilter(t *testing.T) {
	s := servertest.NewSessions(t)
	a1 := s.CreateTask(t, s.A.Key, "say 1")
	a2 := s.CreateTask(t, s.A.Key, "say 1")
	b1 := s.CreateTask(t, s.B.Key, "say 1")
	for _, n := range []int64{a1, a2, b1} {
		s.WaitState(t, n, "idle")
	}
	isA := func(p eventstest.Payload) bool {
		return p.TaskNumber != nil && (*p.TaskNumber == a1 || *p.TaskNumber == a2)
	}
	task := func(n int64) string { return fmt.Sprintf("task=%d", n) }

	refused(t, s.Server, s.CreatePAT(t, s.A.Key, servertest.ScopesBut("team:read")...), eventstest.Options{},
		http.StatusForbidden, "insufficient permissions")
	refused(t, s.Server, "", eventstest.Options{}, http.StatusUnauthorized, "missing authorization header")
	noTasks := s.CreatePAT(t, s.A.Key, servertest.ScopesBut("tasks:read")...)
	refused(t, s.Server, noTasks, eventstest.Options{Query: task(a1)}, http.StatusForbidden, "insufficient permissions")
	refused(t, s.Server, s.A.Key, eventstest.Options{Query: task(b1)}, http.StatusNotFound, "task not found")

	// Without tasks:read: the workspace's events and no task event.
	c := open(t, s.Server, noTasks, eventstest.Options{})
	s.SendMessage(t, s.A.Key, a1, "say 1", "")
	s.TurnWorkspaceRed(t)
	for _, p := range until(t, c, func(p eventstest.Payload) bool { return p.Type == events.WorkspaceState }) {
		if p.TaskNumber != nil {
			t.Fatalf("a credential without tasks:read received %s of task %d", p.Type, *p.TaskNumber)
		}
	}
	if ev, ok := c.Next(200 * time.Millisecond); ok && ev.Decode(t).TaskNumber != nil {
		t.Fatalf("a credential without tasks:read received %s", ev.Name)
	}
	s.WaitState(t, a1, "idle")

	// ?task: that task's events only.
	f := open(t, s.Server, s.A.Key, eventstest.Options{Query: task(a1)})
	s.SendMessage(t, s.A.Key, a2, "say 1", "")
	s.TurnWorkspaceGreen(t)
	id, _ := s.SendMessage(t, s.A.Key, a1, "say 1", "")
	for _, p := range until(t, f, func(p eventstest.Payload) bool { return p.Type == events.TaskMessage && p.Data["id"] == id }) {
		if p.TaskNumber == nil || *p.TaskNumber != a1 {
			t.Fatalf("a stream of task %d received %s (%v)", a1, p.Type, p.TaskNumber)
		}
	}
	s.WaitState(t, a1, "idle")
	s.WaitState(t, a2, "idle")

	// Another member: their own task's events, none of A's, live.
	b := open(t, s.Server, s.B.Key, eventstest.Options{})
	s.SendMessage(t, s.A.Key, a1, "say 1", "")
	bid, _ := s.SendMessage(t, s.B.Key, b1, "say 1", "")
	for _, p := range until(t, b, func(p eventstest.Payload) bool { return p.Type == events.TaskMessage && p.Data["id"] == bid }) {
		if isA(p) {
			t.Fatalf("B received A's %s of task %d", p.Type, *p.TaskNumber)
		}
	}
	s.WaitState(t, a1, "idle")
	s.WaitState(t, b1, "idle")
}

func TestStream_TenViewers(t *testing.T) {
	s := servertest.NewSessions(t)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	base := newest(t, s.Server)
	var mu sync.Mutex
	received := make([][]eventstest.Event, 10)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 10 {
		c := open(t, s.Server, s.A.Key, eventstest.Options{Query: fmt.Sprintf("task=%d", n)})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				ev, ok := c.Next(100 * time.Millisecond)
				if ok {
					mu.Lock()
					received[i] = append(received[i], ev)
					mu.Unlock()
					continue
				}
				select {
				case <-done:
					return
				default:
				}
			}
		}()
	}
	for range 20 {
		s.SendMessage(t, s.A.Key, n, "say 1", "")
		time.Sleep(100 * time.Millisecond)
	}
	eventually(t, "every message delivered and the task idle", func() bool {
		var queued int
		_ = s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_messages WHERE state = 'queued'`).Scan(&queued)
		return queued == 0 && s.State(t, n) == "idle"
	})
	want := after(t, s.Server, base)
	messages := 0
	for _, e := range want {
		if e.Type == events.TaskMessage {
			messages++
		}
	}
	if messages < 20 || !slices.ContainsFunc(want, func(e stored) bool { return e.Type == events.TaskTranscript }) {
		t.Fatalf("%d task.message events and transcript events %v, want 20 messages' events and transcript events", messages, types(want))
	}
	last := want[len(want)-1].ID
	eventually(t, "every viewer has the newest event", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range received {
			if len(r) == 0 || r[len(r)-1].ID != last {
				return false
			}
		}
		return true
	})
	close(done)
	wg.Wait()
	for i, r := range received {
		if len(r) != len(want) {
			t.Fatalf("viewer %d received %d events, want %d", i, len(r), len(want))
		}
		for j, ev := range r {
			if ev.ID != want[j].ID || ev.Name != want[j].Type {
				t.Fatalf("viewer %d event %d: %d %s, want %d %s", i, j, ev.ID, ev.Name, want[j].ID, want[j].Type)
			}
			within(t, ev)
		}
	}
}

func TestStream_CursorPassesEventsItDoesNotSend(t *testing.T) {
	s := servertest.NewSessions(t)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	open(t, s.Server, s.A.Key, eventstest.Options{Query: fmt.Sprintf("task=%d", n)})
	var last int64
	for i := 0; i < 5; i++ {
		last = publishRaw(t, s.Server, events.Task(events.TaskState, n+100, s.B.ID, map[string]string{"from": "idle", "to": "working"}))
	}
	// The stream read past them, so it reads none of them again at the
	// next commit, and the watcher does not count them as owed.
	eventually(t, "the stream's cursor passed the events it does not send", func() bool {
		cs := events.CursorsOf(s.A.ID)
		return len(cs) == 1 && cs[0] == last
	})
}
