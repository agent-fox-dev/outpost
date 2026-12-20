package tasks_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// notesHeader begins every message of the notes of a session.
const notesHeader = "Notes for this session; follow them:"

// newSleepyShared is newShared with the server's own sleep, check-in and
// CI loops slowed to an hour: the test puts tasks to sleep itself.
func newSleepyShared(t *testing.T, opts ...servertest.Option) *shared {
	t.Helper()
	return newShared(t, append([]servertest.Option{servertest.WithOptions(func(o *server.Options) {
		o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
	})}, opts...)...)
}

// putToSleep moves the clock past every limit, runs the sleep check and
// fails the test unless task n fell asleep.
func (s *shared) putToSleep(t *testing.T, n int64) {
	t.Helper()
	s.clock.Advance(31 * time.Minute)
	if err := s.Tasks().RunSleepCheck(tasks.WithRunner(context.Background(), s.Tasks())); err != nil {
		t.Fatalf("the sleep check: %v", err)
	}
	if got := s.State(t, n); got != "asleep" {
		t.Fatalf("task %d is %q after the sleep check, want asleep", n, got)
	}
}

// restart starts the server again on its directories, engine and clock.
func (s *shared) restart(t *testing.T, opts ...servertest.Option) {
	t.Helper()
	s.Server = s.Server.Restart(t, append([]servertest.Option{
		servertest.WithEngine(s.Local), servertest.WithClock(s.clock),
		servertest.WithOptions(func(o *server.Options) {
			o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
		}),
	}, opts...)...)
}

// userRef is a member as the API names one.
type userRef struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// noteView is a note as the API answers it.
type noteView struct {
	ID      string `json:"id"`
	Subject struct {
		Kind string `json:"kind"`
		Ref  any    `json:"ref"`
	} `json:"subject"`
	Author    userRef `json:"author"`
	Text      string  `json:"text"`
	State     string  `json:"state"`
	CreatedAt string  `json:"created_at"`
}

// note posts a note to task n through the key, failing the test on
// anything but 201.
func (s *shared) note(t *testing.T, key string, n int64, text string) noteView {
	t.Helper()
	r := s.Do(t, http.MethodPost, taskPath(n, "notes"), key, map[string]any{"text": text})
	if r.Status != http.StatusCreated {
		t.Fatalf("a note to task %d: status %d: %s", n, r.Status, r.Body)
	}
	var v noteView
	r.JSON(t, &v)
	return v
}

// noteState reads the stored state of note id.
func (s *shared) noteState(t *testing.T, id string) string {
	t.Helper()
	var state string
	if err := s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_notes WHERE id = ?`, id).Scan(&state); err != nil {
		t.Fatalf("reading note %s: %v", id, err)
	}
	return state
}

// userTexts are the texts of the user events among evs, in order.
func userTexts(evs []event) []string {
	var out []string
	for _, e := range ofKind(evs, "user") {
		text, _ := e.Data["text"].(string)
		out = append(out, text)
	}
	return out
}

// notesMessages are the user events among evs that carry notes.
func notesMessages(evs []event) []event {
	var out []event
	for _, e := range ofKind(evs, "user") {
		if text, _ := e.Data["text"].(string); strings.HasPrefix(text, notesHeader) {
			out = append(out, e)
		}
	}
	return out
}

// after is the events after the first notice holding text.
func after(t *testing.T, evs []event, notice string) []event {
	t.Helper()
	for i, e := range evs {
		if e.Kind == "notice" && e.Data["text"] == notice {
			return evs[i+1:]
		}
	}
	t.Fatalf("no notice %q in %+v", notice, evs)
	return nil
}

// noNotesYet fails the test when task n's agent was given a note.
func (s *shared) noNotesYet(t *testing.T, n int64, when string) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	if got := notesMessages(s.transcriptOf(t, n)); len(got) != 0 {
		t.Fatalf("%s the agent was given notes: %v", when, got[0].Data)
	}
}

func TestNotes_NextSession(t *testing.T) {
	t.Parallel()

	t.Run("delivered at the wake, before the message that woke it", func(t *testing.T) {
		t.Parallel()
		s := newSleepyShared(t)
		s.grant(t, s.n, s.B.ID, "driver")
		s.SendMessage(t, s.A.Key, s.n, "sleep 2", "")
		s.WaitState(t, s.n, "working")
		b := s.note(t, s.B.Key, s.n, "use tabs")
		if b.ID == "" || b.Author != (userRef{s.B.ID, "b"}) || b.Text != "use tabs" || b.State != "pending" ||
			b.Subject.Kind != "task" || b.Subject.Ref != float64(s.n) || !servertest.MillisUTC.MatchString(b.CreatedAt) {
			t.Fatalf("b's note: %+v", b)
		}
		a := s.note(t, s.A.Key, s.n, "no emoji")
		s.waitEcho(t, s.n, "sleep 2")
		s.noNotesYet(t, s.n, "in the session the notes were sent in")

		s.putToSleep(t, s.n)
		s.SendMessage(t, s.A.Key, s.n, "go", "")
		s.waitEcho(t, s.n, "go")
		want := notesHeader + "\n- b: use tabs\n- a: no emoji"
		woken := after(t, s.transcriptOf(t, s.n), "woken by a message")
		if got := userTexts(woken); !slices.Equal(got, []string{want, "go"}) {
			t.Fatalf("the woken session's turns are %q, want the notes and then go", got)
		}
		if notes := notesMessages(woken); *notes[0].Author != tasks.AuthorOutpost {
			t.Fatalf("the notes are sent by %v, want outpost", *notes[0].Author)
		}
		for _, id := range []string{a.ID, b.ID} {
			if got := s.noteState(t, id); got != "delivered" {
				t.Fatalf("note %s is %s after the session's start, want delivered", id, got)
			}
		}
	})

	t.Run("a note to an asleep task wakes it", func(t *testing.T) {
		t.Parallel()
		s := newSleepyShared(t)
		s.note(t, s.A.Key, s.n, "first")
		s.noNotesYet(t, s.n, "with the task idle and awake")
		s.putToSleep(t, s.n)
		s.note(t, s.A.Key, s.n, "second")
		want := notesHeader + "\n- a: first\n- a: second"
		s.waitEcho(t, s.n, want)
		if got := userTexts(after(t, s.transcriptOf(t, s.n), "woken by a note")); !slices.Equal(got, []string{want}) {
			t.Fatalf("the woken session's turns are %q, want the notes", got)
		}
	})

	t.Run("delivered when a failed task is retried", func(t *testing.T) {
		t.Parallel()
		s := newSleepyShared(t)
		s.putToSleep(t, s.n)
		s.Local.FailStart("crun: cannot start")
		s.SendMessage(t, s.A.Key, s.n, "go", "")
		s.WaitState(t, s.n, "failed")
		s.note(t, s.A.Key, s.n, "after the failure")
		s.Local.Clear()
		if r := s.Do(t, http.MethodPost, taskPath(s.n, "retry"), s.A.Key, nil); r.Status != http.StatusAccepted {
			t.Fatalf("retrying: status %d: %s", r.Status, r.Body)
		}
		s.waitEcho(t, s.n, "go")
		texts := userTexts(after(t, s.transcriptOf(t, s.n), "crun: cannot start"))
		if len(texts) == 0 || texts[0] != notesHeader+"\n- a: after the failure" {
			t.Fatalf("the retried session's turns are %q, want the notes first", texts)
		}
	})

	t.Run("delivered before the next message after a restart", func(t *testing.T) {
		t.Parallel()
		s := newSleepyShared(t)
		s.note(t, s.A.Key, s.n, "after the restart")
		s.restart(t)
		s.noNotesYet(t, s.n, "after the restart, before a message")
		s.SendMessage(t, s.A.Key, s.n, "m", "")
		s.waitEcho(t, s.n, "m")
		texts := userTexts(s.transcriptOf(t, s.n))
		if want := []string{notesHeader + "\n- a: after the restart", "m"}; !slices.Equal(texts[len(texts)-2:], want) {
			t.Fatalf("the turns after the restart are %q, want %q", texts, want)
		}
	})

	t.Run("not delivered by a relaunch for another member's account", func(t *testing.T) {
		t.Parallel()
		s := newSleepyShared(t)
		s.grant(t, s.n, s.B.ID, "driver")
		n := s.note(t, s.A.Key, s.n, "next time")
		s.SendMessage(t, s.B.Key, s.n, "hi", "")
		s.waitEcho(t, s.n, "hi")
		if execs := s.agentExecs(s.n); len(execs) != 2 {
			t.Fatalf("%d agent starts, want b's relaunch as the second", len(execs))
		}
		s.noNotesYet(t, s.n, "after the relaunch for b's account")
		if got := s.noteState(t, n.ID); got != "pending" {
			t.Fatalf("the note is %s after the relaunch, want pending", got)
		}
	})

	t.Run("notes past 100000 bytes go in several messages", func(t *testing.T) {
		t.Parallel()
		s := newSleepyShared(t)
		var want []string
		for i := range 12 {
			text := strings.Repeat(string(rune('a'+i)), 10000)
			s.note(t, s.A.Key, s.n, text)
			want = append(want, "- a: "+text)
		}
		s.putToSleep(t, s.n)
		s.SendMessage(t, s.A.Key, s.n, "go", "")
		s.waitEcho(t, s.n, "go")
		woken := after(t, s.transcriptOf(t, s.n), "woken by a message")
		msgs := notesMessages(woken)
		if len(msgs) < 2 {
			t.Fatalf("%d notes messages, want several", len(msgs))
		}
		var lines []string
		for _, m := range msgs {
			text := m.Data["text"].(string)
			if len(text) >= 100000 {
				t.Fatalf("a notes message of %d bytes, want each under 100000", len(text))
			}
			lines = append(lines, strings.Split(strings.TrimPrefix(text, notesHeader+"\n"), "\n")...)
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("the notes messages hold %d lines, want the 12 notes whole and in order", len(lines))
		}
		if texts := userTexts(woken); texts[len(texts)-1] != "go" || len(texts) != len(msgs)+1 {
			t.Fatalf("the woken session's turns: %d, want the notes messages and then go", len(texts))
		}
	})
}

func TestNotes_Rejects(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	s.grant(t, s.n, s.C.ID, "watcher")
	for _, tc := range []struct {
		text   string
		status int
	}{
		{"", http.StatusBadRequest},
		{strings.Repeat("x", 10001), http.StatusBadRequest},
		{strings.Repeat("x", 10000), http.StatusCreated},
		{strings.Repeat("é", 10000), http.StatusCreated},
		{strings.Repeat("é", 10001), http.StatusBadRequest},
	} {
		r := s.Do(t, http.MethodPost, taskPath(s.n, "notes"), s.A.Key, map[string]any{"text": tc.text})
		if r.Status != tc.status || (tc.status == http.StatusBadRequest && r.ErrorMessage() != "note must be 1 to 10000 characters") {
			t.Fatalf("a note of %d bytes: status %d: %s, want %d", len(tc.text), r.Status, r.Body, tc.status)
		}
	}
	if r := s.Do(t, http.MethodPost, taskPath(s.n, "notes"), s.A.Key, map[string]any{"text": 7}); r.Status != http.StatusBadRequest {
		t.Fatalf("a note whose text is a number: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, taskPath(s.n, "notes"), s.C.Key, map[string]any{"text": "hi"}); r.Status != http.StatusForbidden ||
		r.ErrorMessage() != "only a driver can do this" {
		t.Fatalf("a note by a Watcher: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, taskPath(s.n, "archive"), s.A.Key, nil); r.Status >= 300 {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, taskPath(s.n, "notes"), s.A.Key, map[string]any{"text": "hi"}); r.Status != http.StatusConflict ||
		r.ErrorMessage() != "task is archived" {
		t.Fatalf("a note to an archived task: status %d: %s", r.Status, r.Body)
	}
	var count int
	if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_notes`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("%d notes stored (%v), want the 2 accepted", count, err)
	}
}

// threadEntry is an entry of a task's thread as the API answers it.
type threadEntry struct {
	Type      string   `json:"type"`
	ID        string   `json:"id"`
	Author    userRef  `json:"author"`
	Text      string   `json:"text"`
	CreatedAt string   `json:"created_at"`
	Path      *string  `json:"path"`
	Line      *int     `json:"line"`
	State     *string  `json:"state"`
	Mentioned *userRef `json:"mentioned"`
}

// thread reads task n's thread through the key.
func (s *shared) thread(t *testing.T, key string, n int64) []threadEntry {
	t.Helper()
	r := s.Do(t, http.MethodGet, taskPath(n, "thread"), key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("task %d's thread: status %d: %s", n, r.Status, r.Body)
	}
	var v struct {
		Entries []threadEntry `json:"entries"`
	}
	r.JSON(t, &v)
	return v.Entries
}

func TestThread(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	s.grant(t, s.n, s.B.ID, "driver")
	s.grant(t, s.n, s.C.ID, "watcher")
	c1 := s.comment(t, s.B.Key, s.n, "a.go", 1, "first")
	s.waitEcho(t, s.n, "Review comment on a.go:1: first")
	note := s.note(t, s.A.Key, s.n, "a note")
	c2 := s.comment(t, s.A.Key, s.n, "b.go", 2, "second")
	s.waitEcho(t, s.n, "Review comment on b.go:2: second")
	s.SendMessage(t, s.A.Key, s.n, "look @c", "")
	s.waitEcho(t, s.n, "look @c")

	entries := s.thread(t, s.C.Key, s.n)
	var types []string
	for _, e := range entries {
		types = append(types, e.Type)
		if e.ID == "" || !servertest.MillisUTC.MatchString(e.CreatedAt) {
			t.Fatalf("an entry without its id or time: %+v", e)
		}
	}
	if !slices.Equal(types, []string{"comment", "note", "comment", "mention"}) {
		t.Fatalf("the thread's types are %v, want comment, note, comment, mention", types)
	}
	first, n, second, m := entries[0], entries[1], entries[2], entries[3]
	switch {
	case first.ID != c1.ID || first.Author != (userRef{s.B.ID, "b"}) || first.Text != "first" ||
		first.Path == nil || *first.Path != "a.go" || first.Line == nil || *first.Line != 1 || first.State != nil:
		t.Fatalf("the first comment: %+v", first)
	case n.ID != note.ID || n.Author != (userRef{s.A.ID, "a"}) || n.Text != "a note" || n.State == nil || *n.State != "pending" || n.Path != nil:
		t.Fatalf("the note: %+v", n)
	case second.ID != c2.ID || second.Author != (userRef{s.A.ID, "a"}) || *second.Path != "b.go" || *second.Line != 2:
		t.Fatalf("the second comment: %+v", second)
	case m.Author != (userRef{s.A.ID, "a"}) || m.Text != "look @c" || m.Mentioned == nil || *m.Mentioned != (userRef{s.C.ID, "c"}) || m.Path != nil:
		t.Fatalf("the mention: %+v", m)
	}

	// The mentioned member's dismissal leaves the thread as it was.
	r := s.Do(t, http.MethodGet, "/api/v1/me/inbox", s.C.Key, nil)
	var inbox struct {
		Mentions []struct {
			ID string `json:"id"`
		} `json:"mentions"`
	}
	r.JSON(t, &inbox)
	if len(inbox.Mentions) != 1 {
		t.Fatalf("c's inbox: %s", r.Body)
	}
	if r := s.Do(t, http.MethodDelete, "/api/v1/me/mentions/"+inbox.Mentions[0].ID, s.C.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("c dismissing the mention: status %d: %s", r.Status, r.Body)
	}
	if again := s.thread(t, s.C.Key, s.n); len(again) != 4 || again[3].Type != "mention" {
		t.Fatalf("the thread after the dismissal: %+v", again)
	}
	if r := s.Do(t, http.MethodGet, taskPath(s.n, "thread"), s.D.Key, nil); r.Status != http.StatusNotFound {
		t.Fatalf("the thread with no role: status %d: %s", r.Status, r.Body)
	}
}
