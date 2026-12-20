package tasks_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events/eventstest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// newClockFixture starts the server on a clock the test moves, with the
// sleep check, the check-ins and the CI polls left to the test: their
// timers fire every hour of real time.
func newClockFixture(t *testing.T, opts ...servertest.Option) (*fixture, *servertest.Clock) {
	t.Helper()
	clock := servertest.NewClock()
	opts = append([]servertest.Option{
		servertest.WithClock(clock),
		servertest.WithOptions(func(o *server.Options) {
			o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
		}),
	}, opts...)
	return newFixture(t, opts...), clock
}

// runCtx is a context carrying the fixture's runner, as the server's own
// requests and loops carry it.
func (f *fixture) runCtx() context.Context { return tasks.WithRunner(bg(), f.s.Tasks()) }

// sleepCheck runs the sleep check once.
func (f *fixture) sleepCheck(t *testing.T) {
	t.Helper()
	if err := f.s.Tasks().RunSleepCheck(f.runCtx()); err != nil {
		t.Fatalf("the sleep check: %v", err)
	}
}

// state reads task n's state from the database, which, unlike a request
// with the member's key, is no client action.
func (f *fixture) state(t *testing.T, n int64) string { return f.stored(t, n, "state") }

// wantState fails the test unless task n is in the state.
func (f *fixture) wantState(t *testing.T, n int64, state, when string) {
	t.Helper()
	if got := f.state(t, n); got != state {
		t.Fatalf("task %d is %q %s, want %q", n, got, when, state)
	}
}

// sessionToken reads the session token of task n from its volume.
func (f *fixture) sessionToken(t *testing.T, n int64) string {
	t.Helper()
	tok := strings.TrimSpace(f.volumeFile(t, n, "home/.outpost/token"))
	if tok == "" {
		t.Fatalf("task %d has no session token", n)
	}
	return tok
}

// putToSleep moves the clock past every limit, runs the sleep check and
// fails the test unless task n fell asleep.
func (f *fixture) putToSleep(t *testing.T, clock *servertest.Clock, n int64) {
	t.Helper()
	clock.Advance(31 * time.Minute)
	f.sleepCheck(t)
	f.wantState(t, n, "asleep", "after the sleep check past every limit")
}

// storedTime reads the time column of task n, failing the test when it
// is not a time.
func (f *fixture) storedTime(t *testing.T, n int64, column string) time.Time {
	t.Helper()
	v := f.stored(t, n, column)
	at, err := time.Parse(audit.TimeLayout, v)
	if err != nil {
		t.Fatalf("%s of task %d is %q: %v", column, n, v, err)
	}
	return at
}

// noticesOf are the texts of the notices among the events.
func noticesOf(events []event) []string {
	var out []string
	for _, e := range ofKind(events, "notice") {
		out = append(out, fmt.Sprint(e.Data["text"]))
	}
	return out
}

// runningContainers counts the containers of task n that run.
func (f *fixture) runningContainers(n int64) int {
	count := 0
	for _, c := range f.containersOf(n) {
		if c.Running {
			count++
		}
	}
	return count
}

func TestSleep_AfterIdleAndNoClient(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)

	created := clock.Now()
	n := f.create(t, f.memberKey, taskBody("web", "sleep 1", nil)).Number
	f.waitState(t, n, "working")
	// The turn ends a minute later on the clock.
	clock.Advance(time.Minute)
	f.waitState(t, n, "idle")
	t0 := clock.Now()
	if got := f.storedTime(t, n, "last_client_at"); !got.Equal(created) {
		t.Fatalf("a new task's last client action is %v, want its creation %v", got, created)
	}
	if got := f.storedTime(t, n, "last_turn_end_at"); !got.Equal(t0) {
		t.Fatalf("the last turn ended at %v, want %v, when its result came", got, t0)
	}
	// The member's last request is at t0.
	f.get(t, f.memberKey, n)
	tok := f.sessionToken(t, n)

	clock.Set(t0.Add(5*time.Minute - time.Second))
	f.sleepCheck(t)
	f.wantState(t, n, "idle", "5 minutes less a second after its turn")
	if f.runningContainers(n) != 1 {
		t.Fatalf("an idle task has %d running containers, want 1", f.runningContainers(n))
	}
	clock.Set(t0.Add(15 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n, "asleep", "15 minutes after the last client action")
	if f.runningContainers(n) != 0 {
		t.Fatalf("an asleep task has %d running containers", f.runningContainers(n))
	}
	if f.stored(t, n, "container_id") != "" {
		t.Fatalf("an asleep task keeps the container id %q", f.stored(t, n, "container_id"))
	}
	dir := f.eng.VolumeDir(containerName(n))
	for _, sub := range []string{"repo", "home"} {
		if _, err := os.Stat(filepath.Join(dir, sub)); err != nil {
			t.Fatalf("the volume lost %s: %v", sub, err)
		}
	}
	if r := f.s.Do(t, http.MethodGet, taskPath(n), tok, nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("the ended session's token answers %d, want 401", r.Status)
	}
	events := f.storedEvents(t, n)
	last := events[len(events)-1]
	if last.Kind != "notice" || last.Data["text"] != "asleep after 5 minutes idle" {
		t.Fatalf("the transcript ends with %+v, want the notice %q", last, "asleep after 5 minutes idle")
	}
	if moves := f.stateMoves(t, n); moves[len(moves)-1] != "asleep" || moves[len(moves)-2] != "idle" {
		t.Fatalf("the state events end %v, want idle then asleep", moves)
	}

	// A later request holds the task awake 15 minutes from it.
	n2 := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n2, "idle")
	t1 := clock.Now()
	clock.Set(t1.Add(time.Minute))
	f.get(t, f.memberKey, n2)
	clock.Set(t1.Add(15 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n2, "idle", "14 minutes after the last client action")
	clock.Set(t1.Add(16 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n2, "asleep", "15 minutes after the last client action")

	// An idle timeout longer than the client rule decides.
	n3 := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n3, "idle")
	t2 := clock.Now()
	if r := f.s.Do(t, http.MethodPatch, taskPath(n3), f.memberKey, map[string]any{"idle_timeout_m": 30}); r.Status != http.StatusOK {
		t.Fatalf("setting the idle timeout: status %d: %s", r.Status, r.Body)
	}
	clock.Set(t2.Add(29 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n3, "idle", "29 minutes into a 30-minute idle timeout")
	clock.Set(t2.Add(30 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n3, "asleep", "at the end of a 30-minute idle timeout")
	if got := noticesOf(f.storedEvents(t, n3)); got[len(got)-1] != "asleep after 30 minutes idle" {
		t.Fatalf("the notices are %q, want the last %q", got, "asleep after 30 minutes idle")
	}
}

func TestIdleTimeout_Set(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	created := f.create(t, f.memberKey, taskBody("web", "hello", nil))
	n := created.Number
	if created.IdleTimeoutM != 5 {
		t.Fatalf("a new task answers idle_timeout_m %d, want 5", created.IdleTimeoutM)
	}
	for _, m := range []int{5, 10, 15, 30} {
		r := f.s.Do(t, http.MethodPatch, taskPath(n), f.memberKey, map[string]any{"idle_timeout_m": m})
		if r.Status != http.StatusOK {
			t.Fatalf("idle_timeout_m %d: status %d: %s", m, r.Status, r.Body)
		}
		var v view
		r.JSON(t, &v)
		if v.IdleTimeoutM != m || v.Number != n {
			t.Fatalf("idle_timeout_m %d answers %+v", m, v)
		}
	}
	const msg = "idle_timeout_m must be 5, 10, 15 or 30"
	for _, bad := range []any{3, 0, 20, 31, "x", nil, 5.5} {
		r := f.s.Do(t, http.MethodPatch, taskPath(n), f.memberKey, map[string]any{"idle_timeout_m": bad})
		if r.Status != http.StatusBadRequest || r.ErrorMessage() != msg {
			t.Fatalf("idle_timeout_m %v: status %d %q, want 400 %q", bad, r.Status, r.ErrorMessage(), msg)
		}
		if got := f.stored(t, n, "idle_timeout_m"); got != "30" {
			t.Fatalf("a refused idle_timeout_m %v changed it to %s", bad, got)
		}
	}
	_, otherKey := f.s.MakeMember(t, "otto")
	r := f.s.Do(t, http.MethodPatch, taskPath(n), otherKey, map[string]any{"idle_timeout_m": 10})
	if r.Status != http.StatusNotFound || r.ErrorMessage() != "task not found" {
		t.Fatalf("another member: status %d %q, want 404 task not found", r.Status, r.ErrorMessage())
	}
	if got := f.get(t, f.memberKey, n).IdleTimeoutM; got != 30 {
		t.Fatalf("the task answers idle_timeout_m %d, want 30", got)
	}
}

// timeline is a drawn sequence of what happens to an idle task, by the
// minute it happens at.
type step struct {
	minute int
	kind   string // turn, person, session, hold
	until  int    // a hold's closing minute
}

// ruleRun plays the steps of one run of the sleep rule on task n and
// keeps what the rule reads: the minutes of the last turn and the last
// client action, and the holds open.
type ruleRun struct {
	f                          *fixture
	rt                         *rapid.T
	ctx                        context.Context
	n                          int64
	token                      string
	lastTurn, lastClient, open int
	releases                   map[int][]func() // the holds closing at each minute
}

// release closes the holds that end at the minute: a client action then.
func (r *ruleRun) release(minute int) {
	for _, release := range r.releases[minute] {
		release()
		r.open--
		r.lastClient = minute
	}
	delete(r.releases, minute)
}

// releaseAll closes every hold still open.
func (r *ruleRun) releaseAll() {
	for _, rs := range r.releases {
		for _, release := range rs {
			release()
		}
	}
}

// play makes the step happen at the minute.
func (r *ruleRun) play(t *testing.T, s step, minute int) {
	f, n := r.f, r.n
	switch s.kind {
	case "turn":
		// The agent's own request: a message with the session token,
		// which is no client action.
		results := len(ofKind(f.storedEvents(t, n), "result"))
		if res := f.s.Do(t, http.MethodPost, messagesPath(n), r.token, map[string]any{"text": "turn"}); res.Status != http.StatusCreated {
			r.rt.Fatalf("a message with the session token: status %d: %s", res.Status, res.Body)
		}
		eventually(t, "the turn's result", func() bool {
			return len(ofKind(f.storedEvents(t, n), "result")) == results+1 && f.state(t, n) == "idle"
		})
		r.lastTurn = minute
	case "person":
		f.get(t, f.memberKey, n)
		r.lastClient = minute
	case "session":
		if res := f.s.Do(t, http.MethodGet, taskPath(n), r.token, nil); res.Status != http.StatusOK {
			r.rt.Fatalf("a request with the session token: status %d: %s", res.Status, res.Body)
		}
	case "hold":
		release := tasks.Hold(r.ctx, n)
		if s.until == minute {
			release()
			r.lastClient = minute
		} else {
			r.open++
			r.releases[s.until] = append(r.releases[s.until], release)
		}
	}
}

func TestSleep_Rule(t *testing.T) {
	fewChecks(t, 12)
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	ctx := f.runCtx()

	rapid.Check(t, func(rt *rapid.T) {
		timeout := rapid.SampledFrom([]int{5, 10, 15, 30}).Draw(rt, "idle_timeout_m")
		steps := rapid.SliceOfN(rapid.Custom(func(rt *rapid.T) step {
			s := step{
				minute: rapid.IntRange(1, 40).Draw(rt, "minute"),
				kind:   rapid.SampledFrom([]string{"turn", "person", "session", "hold"}).Draw(rt, "kind"),
			}
			if s.kind == "hold" {
				s.until = s.minute + rapid.IntRange(0, 20).Draw(rt, "length")
			}
			return s
		}), 1, 8).Draw(rt, "steps")

		n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
		defer f.archive(t, n)
		f.waitState(t, n, "idle")
		if r := f.s.Do(t, http.MethodPatch, taskPath(n), f.memberKey, map[string]any{"idle_timeout_m": timeout}); r.Status != http.StatusOK {
			rt.Fatalf("setting the idle timeout: status %d: %s", r.Status, r.Body)
		}
		tok := f.sessionToken(t, n)
		start := clock.Now()
		r := &ruleRun{f: f, rt: rt, ctx: ctx, n: n, token: tok, releases: map[int][]func(){}}
		defer r.releaseAll()
		for minute := 1; minute <= 90; minute++ {
			clock.Set(start.Add(time.Duration(minute) * time.Minute))
			r.release(minute)
			for _, s := range steps {
				if s.minute == minute {
					r.play(t, s, minute)
				}
			}
			f.sleepCheck(t)
			want := r.open == 0 && minute-r.lastTurn >= timeout && minute-r.lastClient >= 15
			got := f.state(t, n) == "asleep"
			if got != want {
				rt.Fatalf("minute %d (timeout %d, last turn %d, last client %d, holds %d): asleep %v, want %v",
					minute, timeout, r.lastTurn, r.lastClient, r.open, got, want)
			}
			if got {
				return
			}
		}
		rt.Fatalf("the task never fell asleep")
	})

	// The fixed case: a client action at t keeps a task with the idle
	// timeout 5 awake at t+14m; it is asleep at the check at t+16m.
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	at := clock.Now()
	f.get(t, f.memberKey, n)
	clock.Set(at.Add(14 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n, "idle", "14 minutes after the client action")
	clock.Set(at.Add(16 * time.Minute))
	f.sleepCheck(t)
	f.wantState(t, n, "asleep", "16 minutes after the client action")
}

func TestSleep_FreesASlot(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 1 }))
	f.gitWorkspace(t, "web", nil)
	n1 := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n1, "idle")
	n2 := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.wantState(t, n2, "queued", "behind the awake limit")
	f.putToSleep(t, clock, n1)
	f.waitState(t, n2, "idle")

	g, clock2 := newClockFixture(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 2 }))
	g.gitWorkspace(t, "web", nil)
	m1 := g.create(t, g.memberKey, taskBody("web", "hello", nil)).Number
	g.waitState(t, m1, "idle")
	g.putToSleep(t, clock2, m1)
	m2 := g.create(t, g.memberKey, taskBody("web", "hello", nil)).Number
	g.waitState(t, m2, "idle")
	if v := g.create(t, g.memberKey, taskBody("web", "hello", nil)); v.State == "queued" {
		t.Fatalf("a third task with one of two awake is %q, want it admitted", v.State)
	}
}

func TestSleep_NotWhileBusy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// files are the repository's files.
		files map[string]string
		// prompt is the task's first message.
		prompt string
		// busy makes the task busy once it is idle, and answers what ends
		// it; nil keeps the task busy from its start (the prompt's turn).
		busy func(t *testing.T, f *fixture, n int64) (end func())
	}{
		{
			name: "the agent working", prompt: "sleep 3",
		},
		{
			name: "a setup script running", files: scripts("sleep 3\n", ""), prompt: "hello",
			busy: func(t *testing.T, f *fixture, n int64) func() {
				before := len(ofKind(f.storedEvents(t, n), "script"))
				if r := f.s.Do(t, http.MethodPost, taskPath(n, "setup"), f.memberKey, nil); r.Status != http.StatusAccepted {
					t.Fatalf("running setup again: status %d: %s", r.Status, r.Body)
				}
				return func() {
					eventually(t, "the setup's end", func() bool {
						return len(ofKind(f.storedEvents(t, n), "script")) == before+1
					})
				}
			},
		},
		{
			name: "an open stream of the owner", prompt: "hello",
			busy: func(t *testing.T, f *fixture, n int64) func() {
				c := eventstest.Open(t, f.s.URL, f.memberKey, eventstest.Options{Query: fmt.Sprintf("task=%d", n)})
				if c.Status != http.StatusOK {
					t.Fatalf("opening the stream: status %d: %s", c.Status, c.Body)
				}
				return func() {
					c.Close()
					eventually(t, "the stream's end", func() bool {
						select {
						case <-c.Done():
							return true
						default:
							return false
						}
					})
					// The server sees the closing at its next write; a
					// hold is released when the handler returns.
					eventually(t, "the stream's hold released", func() bool { return f.s.Tasks().Holds(n) == 0 })
				}
			},
		},
		{
			name: "a hold", prompt: "hello",
			busy: func(t *testing.T, f *fixture, n int64) func() {
				return tasks.Hold(f.runCtx(), n)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, clock := newClockFixture(t)
			f.gitWorkspace(t, "web", tc.files)
			n := f.create(t, f.memberKey, taskBody("web", tc.prompt, nil)).Number
			var end func()
			if tc.busy == nil {
				f.waitState(t, n, "working")
				end = func() { f.waitState(t, n, "idle") }
			} else {
				f.waitState(t, n, "idle")
				end = tc.busy(t, f, n)
			}
			clock.Advance(31 * time.Minute)
			f.sleepCheck(t)
			if f.state(t, n) == "asleep" {
				t.Fatal("the task fell asleep while busy")
			}
			end()
			// What ended at this time is the latest turn or client action:
			// the limits pass again from it.
			clock.Advance(15 * time.Minute)
			f.sleepCheck(t)
			f.wantState(t, n, "asleep", "once it was no longer busy and the limits passed")
		})
	}
}

// stateMovesSince are the states task n moved to after the first count
// moves.
func stateMovesSince(moves []string, count int) []string {
	if count > len(moves) {
		return nil
	}
	return slices.Clone(moves[count:])
}
