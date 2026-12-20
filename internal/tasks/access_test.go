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

	"github.com/google/uuid"
	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/events/eventstest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// shared is a NewShared server on a test clock with task 1 of A, idle.
type shared struct {
	*servertest.Sessions
	clock *servertest.Clock
	n     int64
}

// newShared starts the server and runs A's task 1 to its first idle.
func newShared(t *testing.T, opts ...servertest.Option) *shared {
	t.Helper()
	clock := servertest.NewClock()
	s := &shared{Sessions: servertest.NewShared(t, append([]servertest.Option{servertest.WithClock(clock)}, opts...)...), clock: clock}
	s.n = s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, s.n, "idle")
	return s
}

// setGeneral sets task n's general access as its owner A.
func (s *shared) setGeneral(t testing.TB, n int64, general string) {
	t.Helper()
	if r := s.Do(t, http.MethodPut, taskPath(n, "access"), s.A.Key, map[string]any{"general": general}); r.Status != http.StatusOK {
		t.Fatalf("setting task %d's general access %s: status %d: %s", n, general, r.Status, r.Body)
	}
}

// grant gives the member the role on task n as its owner A; the role ""
// removes their grant.
func (s *shared) grant(t testing.TB, n int64, userID, role string) {
	t.Helper()
	path := taskPath(n, "grants/"+userID)
	if role == "" {
		if r := s.Do(t, http.MethodDelete, path, s.A.Key, nil); r.Status != http.StatusNoContent {
			t.Fatalf("removing %s's grant on task %d: status %d: %s", userID, n, r.Status, r.Body)
		}
		return
	}
	if r := s.Do(t, http.MethodPut, path, s.A.Key, map[string]any{"role": role}); r.Status != http.StatusOK {
		t.Fatalf("granting %s %s on task %d: status %d: %s", userID, role, n, r.Status, r.Body)
	}
}

// sessionToken reads the session token of task n's running session.
func (s *shared) sessionToken(t testing.TB, n int64) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.Local.VolumeDir(tasks.ContainerName(n)), "home", ".outpost", "token"))
	if err != nil {
		t.Fatalf("task %d's session token: %v", n, err)
	}
	return strings.TrimSpace(string(b))
}

// accessView is a task's access as the API answers it.
type accessView struct {
	General string `json:"general"`
	Grants  []struct {
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
		Role string `json:"role"`
	} `json:"grants"`
}

func TestAccess_Set(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	r := s.Do(t, http.MethodPut, taskPath(s.n, "access"), s.A.Key, map[string]any{"general": "team_watch"})
	var v accessView
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.General != "team_watch" || v.Grants == nil || len(v.Grants) != 0 {
		t.Fatalf("setting team_watch: status %d: %s", r.Status, r.Body)
	}
	r = s.Do(t, http.MethodPut, taskPath(s.n, "grants/"+s.B.ID), s.A.Key, map[string]any{"role": "driver"})
	v = accessView{}
	r.JSON(t, &v)
	if r.Status != http.StatusOK || len(v.Grants) != 1 || v.Grants[0].User.ID != s.B.ID || v.Grants[0].User.Username != "b" ||
		v.Grants[0].Role != "driver" || v.General != "team_watch" {
		t.Fatalf("granting b driver: status %d: %s", r.Status, r.Body)
	}
	// A grant names its member by id or by username.
	if r := s.Do(t, http.MethodPut, taskPath(s.n, "grants/c"), s.A.Key, map[string]any{"role": "watcher"}); r.Status != http.StatusOK ||
		!strings.Contains(string(r.Body), `"username":"c"`) {
		t.Fatalf("granting c watcher by username: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodGet, taskPath(s.n, "access"), s.C.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("GET access as a Watcher: status %d: %s", r.Status, r.Body)
	}
	for _, key := range []string{s.C.Key, s.B.Key} {
		if r := s.Do(t, http.MethodPut, taskPath(s.n, "access"), key, map[string]any{"general": "private"}); r.Status != http.StatusForbidden ||
			r.ErrorMessage() != "only the owner can change this" {
			t.Fatalf("PUT access as a Watcher or Driver: status %d: %s", r.Status, r.Body)
		}
	}
	if r := s.Do(t, http.MethodDelete, taskPath(s.n, "grants/"+s.B.ID), s.A.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("removing b's grant: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodGet, taskPath(s.n, "access"), s.A.Key, nil); strings.Contains(string(r.Body), s.B.ID) {
		t.Fatalf("b's grant is still there: %s", r.Body)
	}
	for _, tc := range []struct {
		method, path string
		body         map[string]any
		status       int
		message      string
	}{
		{http.MethodPut, "/access", map[string]any{"general": "public"}, http.StatusBadRequest, "general must be private, team_watch or team_drive"},
		{http.MethodPut, "/grants/" + s.B.ID, map[string]any{"role": "admin"}, http.StatusBadRequest, "role must be watcher or driver"},
		{http.MethodPut, "/grants/" + uuid.NewString(), map[string]any{"role": "watcher"}, http.StatusNotFound, "member not found"},
		{http.MethodPut, "/grants/nobody", map[string]any{"role": "watcher"}, http.StatusNotFound, "member not found"},
		{http.MethodDelete, "/grants/nobody", nil, http.StatusNotFound, "member not found"},
	} {
		if r := s.Do(t, tc.method, taskPath(s.n)+tc.path, s.A.Key, tc.body); r.Status != tc.status || r.ErrorMessage() != tc.message {
			t.Fatalf("%s %s %v: status %d: %s, want %d %q", tc.method, tc.path, tc.body, r.Status, r.Body, tc.status, tc.message)
		}
	}
}

func TestRole_Rule(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	db := s.DB().SqlDB
	rank := map[string]tasks.MemberRole{"": tasks.RoleNone, "watcher": tasks.RoleWatcher, "driver": tasks.RoleDriver}
	fromGeneral := map[string]tasks.MemberRole{"private": tasks.RoleNone, "team_watch": tasks.RoleWatcher, "team_drive": tasks.RoleDriver}
	rapid.Check(t, func(rt *rapid.T) {
		general := rapid.SampledFrom([]string{"private", "team_watch", "team_drive"}).Draw(rt, "general")
		grantB := rapid.SampledFrom([]string{"", "watcher", "driver"}).Draw(rt, "b")
		grantC := rapid.SampledFrom([]string{"", "watcher", "driver"}).Draw(rt, "c")
		s.setGeneral(t, s.n, general)
		s.grant(t, s.n, s.B.ID, grantB)
		s.grant(t, s.n, s.C.ID, grantC)
		want := map[string]tasks.MemberRole{
			s.A.ID: tasks.RoleOwner,
			s.B.ID: max(rank[grantB], fromGeneral[general]),
			s.C.ID: max(rank[grantC], fromGeneral[general]),
			s.D.ID: fromGeneral[general],
		}
		for id, role := range want {
			got, err := tasks.Role(context.Background(), db, s.n, id)
			if err != nil || got != role {
				rt.Fatalf("general %s, b %q, c %q: %s's role is %v (%v), want %v", general, grantB, grantC, id, got, err, role)
			}
		}
	})
	if tasks.RoleDriver <= tasks.RoleWatcher || tasks.RoleOwner <= tasks.RoleDriver || tasks.RoleWatcher <= tasks.RoleNone {
		t.Fatal("the roles are not ordered none < watcher < driver < owner")
	}
	if got, err := tasks.Role(context.Background(), db, 999, s.A.ID); err != nil || got != tasks.RoleNone {
		t.Fatalf("the role on a task that does not exist: %v (%v)", got, err)
	}
}

// route is a task route as REQ-1.3's table gives it, with the least role
// it admits.
type route struct {
	method, path string
	body         map[string]any
	level        tasks.MemberRole
}

// taskRoutes are the routes of task n, for member other (C) where a route
// names one; takeover and resume are called on the archived task, whose
// refusal comes after the role's check.
func taskRoutes(n, archived int64, other string) []route {
	p := func(rest string) string { return taskPath(n) + rest }
	return []route{
		{http.MethodPost, taskPath(archived, "takeover"), nil, tasks.RoleDriver},
		{http.MethodPost, taskPath(archived, "resume"), nil, tasks.RoleDriver},
		{http.MethodGet, p(""), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/transcript"), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/messages"), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/services"), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/access"), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/checkins"), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/diff"), nil, tasks.RoleWatcher},
		{http.MethodGet, p("/thread"), nil, tasks.RoleWatcher},
		{http.MethodPost, p("/previews"), map[string]any{"port": 3000}, tasks.RoleWatcher},
		{http.MethodPost, p("/messages"), map[string]any{"text": "say 1"}, tasks.RoleDriver},
		{http.MethodDelete, p("/messages/" + uuid.NewString()), nil, tasks.RoleDriver},
		{http.MethodPost, p("/notes"), map[string]any{"text": "a note"}, tasks.RoleDriver},
		{http.MethodPost, p("/comments"), map[string]any{"path": "a.go", "line": 1, "text": "a comment"}, tasks.RoleDriver},
		{http.MethodPost, p("/stop"), nil, tasks.RoleDriver},
		{http.MethodPost, p("/terminal"), nil, tasks.RoleDriver},
		{http.MethodPost, p("/setup"), nil, tasks.RoleDriver},
		{http.MethodPost, p("/checkins"), map[string]any{}, tasks.RoleDriver},
		{http.MethodDelete, p("/checkins/" + uuid.NewString()), nil, tasks.RoleDriver},
		{http.MethodPost, p("/ci-waits"), map[string]any{}, tasks.RoleDriver},
		{http.MethodPut, p("/access"), map[string]any{"general": "private"}, tasks.RoleOwner},
		{http.MethodPut, p("/grants/" + other), map[string]any{"role": "watcher"}, tasks.RoleOwner},
		{http.MethodDelete, p("/grants/" + other), nil, tasks.RoleOwner},
		{http.MethodPatch, p(""), map[string]any{"idle_timeout_m": 10}, tasks.RoleOwner},
		{http.MethodPatch, p(""), map[string]any{"mode": "full"}, tasks.RoleOwner},
		{http.MethodPost, p("/archive"), nil, tasks.RoleOwner},
		{http.MethodPost, p("/retry"), nil, tasks.RoleOwner},
		{http.MethodPost, p("/requests"), map[string]any{"kind": "confirm", "question": "ok?"}, tasks.RoleOwner},
	}
}

// checkRoute calls the route as the member with the role and checks the
// answer: admitted at or above the route's level, refused below it.
func checkRoute(t testing.TB, s *shared, key string, role tasks.MemberRole, rt route) {
	t.Helper()
	r := s.Do(t, rt.method, rt.path, key, rt.body)
	msg := r.ErrorMessage()
	switch {
	case role == tasks.RoleNone:
		if r.Status != http.StatusNotFound || msg != "task not found" {
			t.Fatalf("%s %s with no role: status %d: %s", rt.method, rt.path, r.Status, r.Body)
		}
	case role >= rt.level:
		if r.Status == http.StatusForbidden || msg == "task not found" {
			t.Fatalf("%s %s as %v: status %d: %s, want it admitted", rt.method, rt.path, role, r.Status, r.Body)
		}
	case rt.level == tasks.RoleOwner:
		if r.Status != http.StatusForbidden || msg != "only the owner can change this" {
			t.Fatalf("%s %s as %v: status %d: %s", rt.method, rt.path, role, r.Status, r.Body)
		}
	default:
		if r.Status != http.StatusForbidden || msg != "only a driver can do this" {
			t.Fatalf("%s %s as %v: status %d: %s", rt.method, rt.path, role, r.Status, r.Body)
		}
	}
}

func TestRoutes_ByRole(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	archived := s.CreateTask(t, s.A.Key, "say 2")
	s.WaitState(t, archived, "idle")
	if r := s.Do(t, http.MethodPost, taskPath(archived, "archive"), s.A.Key, nil); r.Status >= 300 {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	roles := map[string]tasks.MemberRole{"": tasks.RoleNone, "watcher": tasks.RoleWatcher, "driver": tasks.RoleDriver}
	rapid.Check(t, func(rt *rapid.T) {
		grant := rapid.SampledFrom([]string{"", "watcher", "driver"}).Draw(rt, "role")
		routes := taskRoutes(s.n, archived, s.C.ID)
		i := rapid.IntRange(0, len(routes)).Draw(rt, "route")
		s.grant(t, s.n, s.B.ID, grant)
		s.grant(t, archived, s.B.ID, grant)
		if i == len(routes) {
			// The task's stream, GET /events?task=<n>.
			c := eventstest.Open(t, s.URL, s.B.Key, eventstest.Options{Query: fmt.Sprintf("task=%d", s.n)})
			defer c.Close()
			if want := map[bool]int{true: http.StatusOK, false: http.StatusNotFound}[grant != ""]; c.Status != want {
				rt.Fatalf("the task's stream as %q: status %d: %s", grant, c.Status, c.Body)
			}
			return
		}
		checkRoute(t, s, s.B.Key, roles[grant], routes[i])
	})

	// A Driver withdraws their own queued message; another member's only
	// the owner does.
	s.grant(t, s.n, s.B.ID, "driver")
	s.SendMessage(t, s.A.Key, s.n, "sleep 3", "")
	s.WaitState(t, s.n, "working")
	bID, _ := s.SendMessage(t, s.B.Key, s.n, "from b", "queue")
	aID, _ := s.SendMessage(t, s.A.Key, s.n, "from a", "queue")
	if r := s.Do(t, http.MethodDelete, taskPath(s.n, "messages/"+aID), s.B.Key, nil); r.Status != http.StatusForbidden ||
		r.ErrorMessage() != "only the owner can change this" {
		t.Fatalf("b withdrawing a's message: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodDelete, taskPath(s.n, "messages/"+bID), s.A.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("a withdrawing b's message: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodDelete, taskPath(s.n, "messages/"+aID), s.A.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("a withdrawing a's message: status %d: %s", r.Status, r.Body)
	}
	s.WaitState(t, s.n, "idle")

	// A session cannot change who may reach its task.
	tok := s.sessionToken(t, s.n)
	for _, rt := range []route{
		{http.MethodPut, taskPath(s.n, "access"), map[string]any{"general": "team_drive"}, tasks.RoleOwner},
		{http.MethodPut, taskPath(s.n, "grants/"+s.C.ID), map[string]any{"role": "driver"}, tasks.RoleOwner},
		{http.MethodDelete, taskPath(s.n, "grants/"+s.B.ID), nil, tasks.RoleOwner},
		{http.MethodPost, taskPath(s.n, "stop"), nil, tasks.RoleDriver},
		{http.MethodPost, taskPath(s.n, "notes"), map[string]any{"text": "from the session"}, tasks.RoleDriver},
		{http.MethodPost, taskPath(s.n, "comments"), map[string]any{"path": "a.go", "line": 1, "text": "x"}, tasks.RoleDriver},
		{http.MethodPost, taskPath(s.n, "takeover"), nil, tasks.RoleDriver},
		{http.MethodPost, taskPath(s.n, "resume"), nil, tasks.RoleDriver},
	} {
		if r := s.Do(t, rt.method, rt.path, tok, rt.body); r.Status != http.StatusForbidden || r.ErrorMessage() != "a session cannot do this" {
			t.Fatalf("%s %s with the session token: status %d: %s", rt.method, rt.path, r.Status, r.Body)
		}
	}
	if r := s.Do(t, http.MethodGet, taskPath(s.n, "access"), tok, nil); r.Status != http.StatusOK {
		t.Fatalf("GET access with the session token: status %d: %s", r.Status, r.Body)
	}
}

func TestTasks_Shared(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	two := s.CreateTask(t, s.A.Key, "say 2")
	three := s.CreateTask(t, s.A.Key, "say 3")
	s.setGeneral(t, s.n, "team_watch")
	s.grant(t, two, s.B.ID, "driver")
	type entry struct {
		Number int64  `json:"number"`
		Role   string `json:"role"`
	}
	list := func(key string) []entry {
		t.Helper()
		r := s.Do(t, http.MethodGet, "/api/v1/tasks?shared=true", key, nil)
		var v struct {
			Tasks []entry `json:"tasks"`
		}
		r.JSON(t, &v)
		if r.Status != http.StatusOK || v.Tasks == nil {
			t.Fatalf("the shared list: status %d: %s", r.Status, r.Body)
		}
		return v.Tasks
	}
	if got := list(s.B.Key); !slices.Equal(got, []entry{{two, "driver"}, {s.n, "watcher"}}) {
		t.Fatalf("b's shared tasks: %v", got)
	}
	if got := list(s.C.Key); !slices.Equal(got, []entry{{s.n, "watcher"}}) {
		t.Fatalf("c's shared tasks: %v", got)
	}
	if got := list(s.A.Key); len(got) != 0 {
		t.Fatalf("a's shared tasks: %v", got)
	}
	// The plain list is still the caller's own tasks.
	r := s.Do(t, http.MethodGet, "/api/v1/tasks", s.A.Key, nil)
	for _, n := range []int64{s.n, two, three} {
		if !strings.Contains(string(r.Body), fmt.Sprintf(`"number":%d,`, n)) {
			t.Fatalf("a's own list lacks task %d: %s", n, r.Body)
		}
	}
}

// taskEvents are the events of task n the client receives within d.
func taskEvents(t *testing.T, c *eventstest.Client, n int64, d time.Duration) []eventstest.Payload {
	t.Helper()
	var out []eventstest.Payload
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return out
		}
		e, ok := c.Next(left)
		if !ok {
			return out
		}
		if p := e.Decode(t); p.TaskNumber != nil && *p.TaskNumber == n {
			out = append(out, p)
		}
	}
}

func TestEvents_Watchers(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	q := eventstest.Options{Query: fmt.Sprintf("task=%d", s.n)}

	// A Watcher's reads are no client action; a Driver's are.
	s.grant(t, s.n, s.B.ID, "watcher")
	before := s.lastClient(t, s.n)
	s.clock.Advance(time.Minute)
	if r := s.Do(t, http.MethodGet, taskPath(s.n, "transcript"), s.B.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("the transcript as a Watcher: status %d: %s", r.Status, r.Body)
	}
	if got := s.lastClient(t, s.n); got != before {
		t.Fatalf("a Watcher's read moved the last client action from %q to %q", before, got)
	}
	s.grant(t, s.n, s.C.ID, "driver")
	if r := s.Do(t, http.MethodGet, taskPath(s.n, "transcript"), s.C.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("the transcript as a Driver: status %d: %s", r.Status, r.Body)
	}
	if got := s.lastClient(t, s.n); got == before {
		t.Fatal("a Driver's read is no client action")
	}
	s.grant(t, s.n, s.C.ID, "")

	// A Watcher's open stream does not hold the task awake; a Driver's does.
	bTask := eventstest.Open(t, s.URL, s.B.Key, q)
	if bTask.Status != http.StatusOK {
		t.Fatalf("b's task stream: status %d: %s", bTask.Status, bTask.Body)
	}
	defer bTask.Close()
	bAll := eventstest.Open(t, s.URL, s.B.Key, eventstest.Options{})
	defer bAll.Close()
	cAll := eventstest.Open(t, s.URL, s.C.Key, eventstest.Options{})
	defer cAll.Close()
	time.Sleep(300 * time.Millisecond)
	if holds := s.Tasks().Holds(s.n); holds != 0 {
		t.Fatalf("a Watcher's stream holds the task: %d holds", holds)
	}
	s.SendMessage(t, s.A.Key, s.n, "say seen", "")
	if len(taskEvents(t, bTask, s.n, 2*time.Second)) == 0 || len(taskEvents(t, bAll, s.n, time.Second)) == 0 {
		t.Fatal("a Watcher's streams received none of the task's events")
	}
	if got := taskEvents(t, cAll, s.n, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("a member with no role received the task's events: %v", got)
	}
	s.grant(t, s.n, s.C.ID, "driver")
	cTask := eventstest.Open(t, s.URL, s.C.Key, q)
	if cTask.Status != http.StatusOK {
		t.Fatalf("c's task stream: status %d: %s", cTask.Status, cTask.Body)
	}
	eventually(t, "the Driver's stream holding the task", func() bool { return s.Tasks().Holds(s.n) == 1 })
	cTask.Close()
	eventually(t, "the Driver's stream releasing the task", func() bool { return s.Tasks().Holds(s.n) == 0 })
	aTask := eventstest.Open(t, s.URL, s.A.Key, q)
	if aTask.Status != http.StatusOK {
		t.Fatalf("a's task stream: status %d: %s", aTask.Status, aTask.Body)
	}
	eventually(t, "the owner's stream holding the task", func() bool { return s.Tasks().Holds(s.n) == 1 })
	aTask.Close()
	s.WaitState(t, s.n, "idle")

	// Without a role, no stream of the task opens and an open one gets
	// none of its later events.
	s.grant(t, s.n, s.B.ID, "")
	if c := eventstest.Open(t, s.URL, s.B.Key, q); c.Status != http.StatusNotFound {
		c.Close()
		t.Fatalf("b's task stream after the grant's removal: status %d", c.Status)
	}
	taskEvents(t, bAll, s.n, 300*time.Millisecond)
	s.SendMessage(t, s.A.Key, s.n, "say unseen", "")
	if got := taskEvents(t, bAll, s.n, time.Second); len(got) != 0 {
		t.Fatalf("b received task events after the grant's removal: %v", got)
	}
}

// lastClient reads task n's last client action.
func (s *shared) lastClient(t *testing.T, n int64) string {
	t.Helper()
	var at string
	if err := s.DB().SqlDB.QueryRow(`SELECT COALESCE(last_client_at, '') FROM outpost_tasks WHERE number = ?`, n).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}
