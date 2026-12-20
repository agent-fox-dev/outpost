package cli_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/cli"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// printed is one line the events command printed.
type printed struct {
	ID         int64          `json:"id"`
	At         string         `json:"at"`
	Type       string         `json:"type"`
	TaskNumber *int64         `json:"task_number"`
	Data       map[string]any `json:"data"`
}

// following is the events command running in the background.
type following struct {
	lines  *bufio.Scanner
	cancel context.CancelFunc
	done   chan error
}

// follow runs `outpost events` with the arguments against the endpoint.
func follow(t *testing.T, endpoint, key string, args ...string) *following {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	root := cli.NewRootCommand()
	root.SetOut(pw)
	root.SetErr(io.Discard)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(append([]string{"--endpoint-url", endpoint, "--api-key", key, "events"}, args...))
	f := &following{lines: bufio.NewScanner(pr), cancel: cancel, done: make(chan error, 1)}
	f.lines.Buffer(make([]byte, 1<<20), 1<<20)
	go func() {
		err := root.ExecuteContext(ctx)
		pw.Close()
		f.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		go func() { _, _ = io.Copy(io.Discard, pr) }()
	})
	return f
}

// next reads the next printed line, failing after 5 s.
func (f *following) next(t *testing.T) printed {
	t.Helper()
	got := make(chan bool, 1)
	go func() { got <- f.lines.Scan() }()
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("the command ended")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no line within 5 s")
	}
	var p printed
	if err := json.Unmarshal(f.lines.Bytes(), &p); err != nil {
		t.Fatalf("not one JSON object: %q: %v", f.lines.Text(), err)
	}
	return p
}

// taskEvents reads task n's stored events after the id, in order.
func taskEvents(t *testing.T, f *taskFixture, n, after int64) []printed {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT id, at, type, data FROM outpost_events WHERE task_number = ? AND id > ? ORDER BY id`, n, after)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []printed
	for rows.Next() {
		var p printed
		var data string
		if err := rows.Scan(&p.ID, &p.At, &p.Type, &data); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(data), &p.Data)
		out = append(out, p)
	}
	return out
}

// within polls cond every 20 ms, failing after the timeout.
func within(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after %v: %s", timeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEventsCommand_Prints(t *testing.T) {
	f := newTaskFixture(t)
	n := f.createTask(t, "say 1")
	f.waitState(t, n, "idle")
	stored := taskEvents(t, f, n, 0)
	if len(stored) < 5 {
		t.Fatalf("%d events of task %d, want at least 5", len(stored), n)
	}
	e2 := stored[1].ID

	c := follow(t, f.s.URL, f.memberKey, "--after", num(e2), "--task", num(n))
	for _, want := range stored[2:5] {
		got := c.next(t)
		if got.ID != want.ID || got.Type != want.Type || got.At != want.At || got.TaskNumber == nil || *got.TaskNumber != n {
			t.Fatalf("printed %+v, want event %d %s of task %d", got, want.ID, want.Type, n)
		}
	}
	if newest := stored[len(stored)-1].ID; stored[4].ID != newest {
		for c.next(t).ID != newest {
		}
	}

	send := func() []printed {
		t.Helper()
		before := taskEvents(t, f, n, 0)
		r := f.s.Do(t, http.MethodPost, taskPath(n, "/messages"), f.memberKey, map[string]any{"text": "say 1"})
		if r.Status != http.StatusCreated {
			t.Fatalf("sending a message: status %d: %s", r.Status, r.Body)
		}
		f.waitState(t, n, "idle")
		return taskEvents(t, f, n, before[len(before)-1].ID)
	}
	sent := send()
	var last int64
	for i, want := range sent {
		got := c.next(t)
		if got.ID != want.ID || (i == 0 && got.Type != events.TaskMessage) {
			t.Fatalf("after the message: printed %d %s, want %d %s", got.ID, got.Type, want.ID, want.Type)
		}
		last = got.ID
	}

	// The server ends the stream: the command comes back after the last
	// event it printed.
	var userID string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT owner_id FROM outpost_tasks WHERE number = ?`, n).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	events.CloseStreams()
	within(t, "the stream ended", time.Second, func() bool { return len(events.CursorsOf(userID)) == 0 })
	within(t, "the command reconnected after its last event", 2*time.Second, func() bool {
		cs := events.CursorsOf(userID)
		return len(cs) == 1 && cs[0] == last
	})
	for _, want := range send() {
		if got := c.next(t); got.ID != want.ID {
			t.Fatalf("after the reconnect: printed %d %s, want %d %s once each, in order", got.ID, got.Type, want.ID, want.Type)
		}
	}

	c.cancel()
	select {
	case err := <-c.done:
		if code := apikit.CLIExitCode(err); code != 0 {
			t.Fatalf("interrupted: exit code %d (%v), want 0", code, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not end when its context was cancelled")
	}
}

func TestEventsCommand_Errors(t *testing.T) {
	f := newTaskFixture(t)
	n := f.createTask(t, "say 1")
	f.waitState(t, n, "idle")
	if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_events_state SET pruned_through = 3`); err != nil {
		t.Fatal(err)
	}
	_, otherKey := f.s.MakeMember(t, "otto")
	for _, tc := range []struct {
		key     string
		args    []string
		message string
	}{
		{f.memberKey, []string{"events", "--after", "1"}, "event 1 is older than 7 days; reload"},
		{otherKey, []string{"events", "--task", num(n)}, "task not found"},
	} {
		code, stdout, _ := run(t, f.s.URL, tc.key, tc.args...)
		if code != 1 || !strings.Contains(stdout, tc.message) {
			t.Fatalf("%v: exit %d, stdout\n%s\nwant exit 1 and %q", tc.args, code, stdout, tc.message)
		}
	}
}

func TestEventsCommand_ResumesAStreamThatEndedBeforeAnyEvent(t *testing.T) {
	f := newTaskFixture(t)
	n := f.createTask(t, "say 1")
	f.waitState(t, n, "idle")
	var userID string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT owner_id FROM outpost_tasks WHERE number = ?`, n).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	before := taskEvents(t, f, n, 0)
	start := before[len(before)-1].ID

	// Without --after the command follows new events only; the server
	// ends the stream before it printed one.
	c := follow(t, f.s.URL, f.memberKey, "--task", num(n))
	within(t, "the stream opened", 2*time.Second, func() bool { return len(events.CursorsOf(userID)) == 1 })
	events.CloseStreams()
	within(t, "the stream ended", time.Second, func() bool { return len(events.CursorsOf(userID)) == 0 })

	// Events committed before the command comes back are printed too.
	if r := f.s.Do(t, http.MethodPost, taskPath(n, "/messages"), f.memberKey, map[string]any{"text": "say 1"}); r.Status != http.StatusCreated {
		t.Fatalf("sending a message: status %d: %s", r.Status, r.Body)
	}
	want := taskEvents(t, f, n, start)
	if got := c.next(t); got.ID != want[0].ID {
		t.Fatalf("after the reconnect the command printed event %d %s first, want %d %s, the first after the stream's start", got.ID, got.Type, want[0].ID, want[0].Type)
	}
}
