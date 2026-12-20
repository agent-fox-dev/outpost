package tasks_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// indexOf is the index of the first event that is a notice holding text,
// or a user event holding it with kind "user"; -1 when there is none.
func indexOf(events []event, kind, text string) int {
	for i, e := range events {
		if e.Kind == kind && e.Data["text"] == text {
			return i
		}
	}
	return -1
}

func TestWake_OnMessage(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", scripts(appendTo("ran", "setup"), appendTo("ran", "resume")))
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	f.putToSleep(t, clock, n)
	moves := len(f.stateMoves(t, n))
	execs := len(f.agentExecs(n))

	r := f.send(t, n, map[string]any{"text": "again"})
	if r.Status != http.StatusCreated {
		t.Fatalf("a message to an asleep task: status %d: %s", r.Status, r.Body)
	}
	var m message
	r.JSON(t, &m)
	if m.State != "queued" {
		t.Fatalf("a message to an asleep task is %q, want queued", m.State)
	}
	eventually(t, "the woken turn's answer", func() bool {
		return hasAgentText(f.storedEvents(t, n), "echo: again") && f.state(t, n) == "idle"
	})
	if got := stateMovesSince(f.stateMoves(t, n), moves); !slices.Equal(got, []string{"queued", "starting", "working", "idle"}) {
		t.Fatalf("the woken task moved through %v, want queued, starting, working, idle", got)
	}
	if got := lines(f.volumeFile(t, n, "home/ran")); !slices.Equal(got, []string{"setup", "resume", "resume"}) {
		t.Fatalf("the scripts ran %q, want setup, resume, then resume again", got)
	}
	events := f.storedEvents(t, n)
	woken, user := indexOf(events, "notice", "woken by a message"), indexOf(events, "user", "again")
	if woken < 0 || user < 0 || woken > user {
		t.Fatalf("the notice %q (at %d) does not come before the user event again (at %d)", "woken by a message", woken, user)
	}
	all := f.agentExecs(n)
	if len(all) != execs+1 {
		t.Fatalf("%d agent execs after the wake, want %d", len(all), execs+1)
	}
	if session := f.stored(t, n, "session_id"); !strings.Contains(strings.Join(all[len(all)-1].Cmd, " "), "--resume "+session) {
		t.Fatalf("the woken agent ran %q, want it to resume %s", all[len(all)-1].Cmd, session)
	}
}

func TestWake_Triggers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		trigger func(f *fixture, n int64) error
		notice  string
		message string
	}{
		{
			name:    "a package's wake",
			trigger: func(f *fixture, n int64) error { return tasks.Wake(f.runCtx(), n, "a gate result") },
			notice:  "woken by a gate result",
		},
		{
			name:    "a system message",
			trigger: func(f *fixture, n int64) error { return tasks.SendSystem(f.runCtx(), n, "x", "a check-in") },
			notice:  "woken by a check-in",
			message: "x",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, clock := newClockFixture(t)
			f.gitWorkspace(t, "web", nil)
			n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
			f.waitState(t, n, "idle")
			f.putToSleep(t, clock, n)
			if err := tc.trigger(f, n); err != nil {
				t.Fatalf("waking: %v", err)
			}
			eventually(t, "the woken task idle with the notice", func() bool {
				return f.state(t, n) == "idle" && indexOf(f.storedEvents(t, n), "notice", tc.notice) >= 0 &&
					(tc.message == "" || hasAgentText(f.storedEvents(t, n), "echo: "+tc.message))
			})
			if f.runningContainers(n) != 1 {
				t.Fatalf("the woken task has %d running containers, want 1", f.runningContainers(n))
			}
			if tc.message != "" {
				user := userEvent(t, f.storedEvents(t, n), tc.message)
				if user.Author == nil || *user.Author != "outpost" {
					t.Fatalf("the message %q is by %v, want outpost", tc.message, user.Author)
				}
				if got := texts(f.received(t, n)); got[len(got)-1] != tc.message {
					t.Fatalf("the agent received %q, last want %q", got, tc.message)
				}
			}
			woke := clock.Now()
			if got := f.storedTime(t, n, "last_turn_end_at"); !got.Equal(woke) {
				t.Fatalf("the woken task's last turn ended at %v, want %v, when it reached idle", got, woke)
			}
			clock.Set(woke.Add(5*time.Minute - time.Second))
			f.sleepCheck(t)
			f.wantState(t, n, "idle", "5 minutes less a second after it was woken")
			clock.Set(woke.Add(5 * time.Minute))
			f.sleepCheck(t)
			f.wantState(t, n, "asleep", "5 minutes after it was woken")
		})
	}
}

func TestWake_AtTheLimit(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 1 }))
	f.gitWorkspace(t, "web", nil)
	n1 := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n1, "idle")
	f.putToSleep(t, clock, n1)
	n2 := f.create(t, f.memberKey, taskBody("web", "sleep 30", nil)).Number
	f.waitState(t, n2, "working")

	if r := f.send(t, n1, map[string]any{"text": "wake up"}); r.Status != http.StatusCreated {
		t.Fatalf("a message to an asleep task: status %d: %s", r.Status, r.Body)
	}
	f.wantState(t, n1, "queued", "woken at the awake limit")
	if f.runningContainers(n1) != 0 {
		t.Fatalf("a task queued at the limit has %d running containers", f.runningContainers(n1))
	}
	f.archived(t, n2)
	eventually(t, "the woken task's answer", func() bool {
		return hasAgentText(f.storedEvents(t, n1), "echo: wake up") && f.state(t, n1) == "idle"
	})
}

func TestWake_NotArchivedOrFailed(t *testing.T) {
	t.Parallel()
	f, _ := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	ctx := f.runCtx()

	archived := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, archived, "idle")
	f.archived(t, archived)
	f.eng.FailStart("no room")
	failed := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, failed, "failed")
	f.eng.Clear()
	awake := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, awake, "idle")

	containers := len(f.eng.Containers())
	for _, tc := range []struct {
		n     int64
		want  string
		state string
	}{
		{archived, "task is archived", "archived"},
		{failed, "task failed; retry it first", "failed"},
		{awake, "", "idle"},
	} {
		events, moves := len(f.storedEvents(t, tc.n)), len(f.stateMoves(t, tc.n))
		err := tasks.Wake(ctx, tc.n, "a gate result")
		switch {
		case tc.want == "" && err != nil:
			t.Fatalf("waking an awake task: %v", err)
		case tc.want != "" && (err == nil || err.Error() != tc.want):
			t.Fatalf("waking a %s task: %v, want %q", tc.state, err, tc.want)
		}
		if got := len(f.storedEvents(t, tc.n)); got != events {
			t.Fatalf("waking a %s task appended %d events", tc.state, got-events)
		}
		if got := len(f.stateMoves(t, tc.n)); got != moves {
			t.Fatalf("waking a %s task published %d state events", tc.state, got-moves)
		}
		f.wantState(t, tc.n, tc.state, "after the wake")
	}
	if got := len(f.eng.Containers()); got != containers {
		t.Fatalf("the wakes started %d containers", got-containers)
	}
}

func TestWake_NewSessionToken(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	tok1 := f.sessionToken(t, n)
	f.putToSleep(t, clock, n)
	if err := tasks.Wake(f.runCtx(), n, "a gate result"); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, n, "idle")
	tok2 := f.sessionToken(t, n)
	if tok2 == tok1 {
		t.Fatal("the woken session kept the token of the session before")
	}
	if r := f.s.Do(t, http.MethodGet, taskPath(n), tok2, nil); r.Status != http.StatusOK {
		t.Fatalf("the new token answers %d: %s", r.Status, r.Body)
	}
	if r := f.s.Do(t, http.MethodGet, taskPath(n), tok1, nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("the old token answers %d, want 401", r.Status)
	}
}
