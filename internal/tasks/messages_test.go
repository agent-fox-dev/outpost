package tasks_test

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestMessages_ToAnIdleAgentStartATurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")

	r := f.send(t, n, map[string]any{"text": "next"})
	if r.Status != http.StatusCreated {
		t.Fatalf("sending to an idle task: status %d: %s", r.Status, r.Body)
	}
	var fields map[string]any
	r.JSON(t, &fields)
	if got := sortedKeys(fields); !slices.Equal(got, []string{"author", "created_at", "id", "mode", "state", "text"}) {
		t.Fatalf("the message has the fields %v", got)
	}
	var m message
	r.JSON(t, &m)
	if _, err := uuid.Parse(m.ID); err != nil || m.Text != "next" || m.Mode != "queue" || m.State != "delivered" ||
		m.Author != f.memberID {
		t.Fatalf("message %+v, want next, queue, delivered, by %s", m, f.memberID)
	}
	if _, err := time.Parse(audit.TimeLayout, m.CreatedAt); err != nil {
		t.Fatalf("created_at %q: %v", m.CreatedAt, err)
	}
	f.waitState(t, n, "idle")
	events := f.transcript(t, f.memberKey, n)
	user := userEvent(t, events, "next")
	if user.Author == nil || *user.Author != f.memberID {
		t.Fatalf("the user event of next is by %v, want the owner %s", user.Author, f.memberID)
	}
	answered := false
	for _, e := range ofKind(events, "agent") {
		if e.Data["text"] == "echo: next" {
			answered = e.Seq > user.Seq
		}
	}
	if !answered {
		t.Fatalf("the agent's answer to next does not follow its user event: %+v", events)
	}
	if got := texts(f.received(t, n)); !slices.Equal(got, []string{"hello", "next"}) {
		t.Fatalf("the agent received %q", got)
	}

	// After a start whose prompt was sent, no agent runs; a message starts
	// it again, resuming its session.
	if err := f.s.Tasks().Start(bg(), n); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, n, "idle")
	before := len(f.agentExecs(n))
	if m := f.sendMessage(t, n, "again", ""); m.State != "delivered" {
		t.Fatalf("a message to an idle task with no agent running is %q, want delivered", m.State)
	}
	f.waitState(t, n, "idle")
	execs := f.agentExecs(n)
	if len(execs) != before+1 {
		t.Fatalf("%d agent execs after the message, want %d", len(execs), before+1)
	}
	cmd := strings.Join(execs[len(execs)-1].Cmd, " ")
	if session := f.stored(t, n, "session_id"); session == "" || !strings.Contains(cmd, "--resume "+session) {
		t.Fatalf("the agent started as %q, want it to resume the session %q", cmd, session)
	}
	if !hasAgentText(f.transcript(t, f.memberKey, n), "echo: again") {
		t.Fatal("the agent did not answer the message")
	}
}

// deliveredInOrder checks that task n's agent read the texts, each when
// no turn ran, and that the transcript's user events hold them in order,
// each after the result of the turn before.
func (f *fixture) deliveredInOrder(t *testing.T, n int64, want []string) {
	t.Helper()
	got := f.received(t, n)
	if !slices.Equal(texts(got), want) {
		t.Fatalf("task %d's agent received %q, want %q", n, texts(got), want)
	}
	for _, m := range got {
		if !m.ResultWritten {
			t.Fatalf("task %d's agent received %q during a turn", n, m.Text)
		}
	}
	events := f.transcript(t, f.memberKey, n)
	users := ofKind(events, "user")
	var userTexts []string
	for _, u := range users {
		userTexts = append(userTexts, u.Data["text"].(string))
	}
	if !slices.Equal(userTexts, want) {
		t.Fatalf("task %d's user events hold %q, want %q", n, userTexts, want)
	}
	results := ofKind(events, "result")
	for i, u := range users {
		if u.Author == nil || *u.Author != f.memberID {
			t.Fatalf("the user event of %q is by %v", want[i], u.Author)
		}
		before := 0
		for _, res := range results {
			if res.Seq < u.Seq {
				before++
			}
		}
		if before != i {
			t.Fatalf("the user event of %q follows %d results, want %d", want[i], before, i)
		}
	}
	if len(results) != len(want) {
		t.Fatalf("task %d has %d results, want %d", n, len(results), len(want))
	}
}

func TestMessages_QueuedWhileBusy(t *testing.T) {
	t.Parallel()
	t.Run("working", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.gitWorkspace(t, "web", nil)
		n := f.create(t, f.memberKey, taskBody("web", "sleep 2", nil)).Number
		f.waitState(t, n, "working")

		a := f.sendMessage(t, n, "a", "queue")
		b := f.sendMessage(t, n, "b", "")
		for _, m := range []message{a, b} {
			if m.State != "queued" || m.Mode != "queue" {
				t.Fatalf("message %+v, want queued in mode queue", m)
			}
		}
		q := f.queue(t, n)
		if len(q) != 2 || q[0].ID != a.ID || q[1].ID != b.ID || q[0].Text != "a" || q[1].Text != "b" {
			t.Fatalf("the queue is %+v, want a then b", q)
		}
		if users := ofKind(f.transcript(t, f.memberKey, n), "user"); len(users) != 1 {
			t.Fatalf("user events while a and b wait: %+v, want the prompt's only", users)
		}

		f.waitState(t, n, "idle")
		if q := f.queue(t, n); len(q) != 0 {
			t.Fatalf("the queue is %+v after the turns, want it empty", q)
		}
		f.deliveredInOrder(t, n, []string{"sleep 2", "a", "b"})
	})

	t.Run("queued or starting", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 1 }))
		f.gitWorkspace(t, "slow", scripts("sleep 2\n", ""))
		f.gitWorkspace(t, "fast", nil)

		x := f.create(t, f.memberKey, taskBody("slow", "hello x", nil))
		y := f.create(t, f.memberKey, taskBody("fast", "hello y", nil))
		if x.State != "starting" || y.State != "queued" {
			t.Fatalf("the tasks are %s and %s, want starting and queued", x.State, y.State)
		}
		for _, tc := range []struct {
			n                int64
			text, mode, task string
		}{
			{x.Number, "x1", "queue", "starting"}, {x.Number, "x2", "steer", "starting"},
			{y.Number, "y1", "queue", "queued"}, {y.Number, "y2", "steer", "queued"},
		} {
			if m := f.sendMessage(t, tc.n, tc.text, tc.mode); m.State != "queued" || m.Mode != tc.mode {
				t.Fatalf("%s sent to a %s task: %+v, want queued in mode %s", tc.text, tc.task, m, tc.mode)
			}
			if got := f.get(t, f.memberKey, tc.n).State; got != tc.task {
				t.Fatalf("task %d is %s after %s, want %s", tc.n, got, tc.text, tc.task)
			}
		}

		f.waitState(t, x.Number, "idle")
		f.deliveredInOrder(t, x.Number, []string{"hello x", "x1", "x2"})
		if q := f.queue(t, y.Number); len(q) != 2 {
			t.Fatalf("the queued task's queue is %+v, want y1 and y2", q)
		}
		if err := f.s.Tasks().Start(bg(), y.Number); err != nil {
			t.Fatal(err)
		}
		f.waitState(t, y.Number, "idle")
		f.deliveredInOrder(t, y.Number, []string{"hello y", "y1", "y2"})
	})
}

func TestMessages_SteerDuringTheTurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "sleep 3", nil)).Number
	f.waitState(t, n, "working")
	time.Sleep(time.Second)

	m := f.sendMessage(t, n, "stop that", "steer")
	if m.State != "delivered" || m.Mode != "steer" {
		t.Fatalf("a steered message to a working task: %+v, want delivered in mode steer", m)
	}
	if results := ofKind(f.transcript(t, f.memberKey, n), "result"); len(results) != 0 {
		t.Fatalf("the turn ended before the steered message was answered: %+v", results)
	}
	f.waitState(t, n, "idle")

	got := f.received(t, n)
	want := []agenttest.Message{{Text: "sleep 3", ResultWritten: true}, {Text: "stop that", ResultWritten: false}}
	if len(got) != len(want) {
		t.Fatalf("the agent received %+v, want the prompt then the steered message", got)
	}
	for i := range want {
		if got[i].Text != want[i].Text || got[i].ResultWritten != want[i].ResultWritten {
			t.Fatalf("message %d the agent received: %+v, want %+v", i, got[i], want[i])
		}
	}
	events := f.transcript(t, f.memberKey, n)
	steered := userEvent(t, events, "stop that")
	results := ofKind(events, "result")
	if len(results) != 1 {
		t.Fatalf("results %+v, want the one of the turn the message was steered into", results)
	}
	resultAt, err := time.Parse(audit.TimeLayout, results[0].At)
	if err != nil {
		t.Fatal(err)
	}
	if !got[1].At.Before(resultAt.Add(time.Millisecond)) {
		t.Fatalf("the agent read the steered message at %v, after its turn's result at %v", got[1].At, resultAt)
	}
	for _, e := range events {
		if (e.Kind == "agent" || e.Kind == "tool" || e.Kind == "result") && e.Seq < steered.Seq {
			t.Fatalf("the agent's %s event %d comes before the steered message's user event %d", e.Kind, e.Seq, steered.Seq)
		}
	}
	if !hasAgentText(events, "echo: stop that") {
		t.Fatal("the agent did not answer the steered message")
	}
}

func TestMessages_RejectsBadMessages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.s.ConnectAccount(t, f.memberKey, "codex", "api_key", "cx")
	f.gitWorkspace(t, "web", nil)

	f.eng.FailStart("no room for the container")
	failed := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	f.waitState(t, failed, "failed")
	f.eng.Clear()
	idle := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	codex := f.create(t, f.memberKey, taskBody("web", "sleep 5", map[string]any{"agent": "codex", "model": "gpt-5"})).Number
	f.waitState(t, idle, "idle")
	f.waitState(t, codex, "working")

	const badText = "text must be 1 to 100000 bytes"
	for _, tc := range []struct {
		name   string
		n      int64
		body   map[string]any
		status int
		msg    string
	}{
		{"steering a working codex", codex, map[string]any{"text": "stop", "mode": "steer"}, http.StatusConflict,
			"codex takes messages between turns; send it queued"},
		{"empty text", idle, map[string]any{"text": ""}, http.StatusBadRequest, badText},
		{"no text", idle, map[string]any{"mode": "queue"}, http.StatusBadRequest, badText},
		{"text not a string", idle, map[string]any{"text": 7}, http.StatusBadRequest, badText},
		{"100001 bytes", idle, map[string]any{"text": strings.Repeat("x", 100001)}, http.StatusBadRequest, badText},
		{"50001 two-byte characters", idle, map[string]any{"text": strings.Repeat("é", 50001)}, http.StatusBadRequest, badText},
		{"mode push", idle, map[string]any{"text": "hi", "mode": "push"}, http.StatusBadRequest, "mode must be queue or steer"},
		{"a failed task", failed, map[string]any{"text": "hi"}, http.StatusConflict, "task failed; retry it first"},
	} {
		before := f.transcript(t, f.memberKey, tc.n)
		r := f.send(t, tc.n, tc.body)
		if r.Status != tc.status || r.ErrorMessage() != tc.msg {
			t.Errorf("%s: status %d %q, want %d %q", tc.name, r.Status, r.ErrorMessage(), tc.status, tc.msg)
		}
		if c := f.countMessages(t, tc.n); c != 0 {
			t.Errorf("%s: %d messages stored, want none", tc.name, c)
		}
		if after := f.transcript(t, f.memberKey, tc.n); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the transcript changed from %d to %d events", tc.name, len(before), len(after))
		}
	}

	for _, text := range []string{strings.Repeat("x", 100000), strings.Repeat("é", 50000)} {
		if r := f.send(t, idle, map[string]any{"text": text}); r.Status != http.StatusCreated {
			t.Errorf("a text of %d bytes: status %d: %s", len(text), r.Status, r.ErrorMessage())
		}
	}
	if c := f.countMessages(t, idle); c != 2 {
		t.Fatalf("%d messages stored for the texts of 100000 bytes, want 2", c)
	}
	f.waitState(t, idle, "idle")
}

func TestMessages_Withdraw(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "sleep 2", nil)).Number
	f.waitState(t, n, "working")

	a := f.sendMessage(t, n, "a", "queue")
	r := f.s.Do(t, http.MethodDelete, messagesPath(n, a.ID), f.memberKey, nil)
	if r.Status != http.StatusNoContent || len(r.Body) != 0 {
		t.Fatalf("withdrawing a queued message: status %d, body %q", r.Status, r.Body)
	}
	if q := f.queue(t, n); len(q) != 0 {
		t.Fatalf("the queue holds %+v after the withdrawal", q)
	}
	f.waitState(t, n, "idle")
	if got := texts(f.received(t, n)); !slices.Equal(got, []string{"sleep 2"}) {
		t.Fatalf("the agent received %q, want the prompt only", got)
	}
	for _, e := range ofKind(f.transcript(t, f.memberKey, n), "user") {
		if e.Data["text"] == "a" {
			t.Fatal("the withdrawn message is in the transcript")
		}
	}

	b := f.sendMessage(t, n, "b", "")
	r = f.s.Do(t, http.MethodDelete, messagesPath(n, b.ID), f.memberKey, nil)
	if r.Status != http.StatusConflict || r.ErrorMessage() != "message already delivered" {
		t.Fatalf("withdrawing a delivered message: status %d %q", r.Status, r.ErrorMessage())
	}
	r = f.s.Do(t, http.MethodDelete, messagesPath(n, uuid.NewString()), f.memberKey, nil)
	if r.Status != http.StatusNotFound || r.ErrorMessage() != "message not found" {
		t.Fatalf("withdrawing an unknown message: status %d %q", r.Status, r.ErrorMessage())
	}
	f.waitState(t, n, "idle")
}

func TestMessages_ToATaskWhoseContainerIsGone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.s.ConnectAccount(t, f.memberKey, "codex", "api_key", "cx")
	f.gitWorkspace(t, "web", scripts("", "true\n"))
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"claude code", taskBody("web", "hi", nil)},
		{"codex", taskBody("web", "hi", map[string]any{"agent": "codex", "model": "gpt-5"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := f.create(t, f.memberKey, tc.body).Number
			eventually(t, "the prompt was not answered", func() bool {
				return f.stored(t, n, "state") == "idle" && hasAgentText(f.transcript(t, f.memberKey, n), "echo: hi")
			})
			// As after the host restarted: the container is gone, the agent
			// with it, and the server never noticed.
			if err := f.eng.Remove(context.Background(), f.stored(t, n, "container_id")); err != nil {
				t.Fatal(err)
			}
			f.sendMessage(t, n, "again", "")
			eventually(t, "the message was not answered", func() bool {
				return f.stored(t, n, "state") == "idle" && hasAgentText(f.transcript(t, f.memberKey, n), "echo: again")
			})
			if containers := f.containersOf(n); len(containers) != 2 || !containers[0].Removed || containers[1].Removed {
				t.Fatalf("the task's containers %+v, want a new one after the gone one", containers)
			}
			for _, m := range f.queue(t, n) {
				if m.State == "queued" {
					t.Fatalf("a message is still queued: %+v", m)
				}
			}
		})
	}
}

// stateMoves answers the states task n moved to, from its task.state
// events, in order.
func (f *fixture) stateMoves(t *testing.T, n int64) []string {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT json_extract(data, '$.to') FROM outpost_events WHERE task_number = ? AND type = 'task.state' ORDER BY id`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var to string
		if err := rows.Scan(&to); err != nil {
			t.Fatal(err)
		}
		out = append(out, to)
	}
	return out
}

func TestMessages_SteerTheAgentTakesAfterItsResult(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "late 2", nil)).Number
	f.waitState(t, n, "working")
	time.Sleep(500 * time.Millisecond)

	// The agent reads the steered message only after its turn's result,
	// and answers it in a turn of its own.
	if m := f.sendMessage(t, n, "and this", "steer"); m.State != "delivered" {
		t.Fatalf("the steered message: %+v, want delivered", m)
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(ofKind(f.transcript(t, f.memberKey, n), "result")) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the agent did not answer the steered message in a turn of its own: %+v", f.transcript(t, f.memberKey, n))
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.waitState(t, n, "idle")

	// The task works while the agent does: idle at the first result,
	// working again with the agent's own turn, idle at its result.
	moves := f.stateMoves(t, n)
	if len(moves) < 3 || !slices.Equal(moves[len(moves)-3:], []string{"idle", "working", "idle"}) {
		t.Fatalf("the task moved to %v, want it to end idle, working, idle", moves)
	}
	if !hasAgentText(f.transcript(t, f.memberKey, n), "echo: and this") {
		t.Fatal("the transcript does not hold the agent's answer to the steered message")
	}
}
