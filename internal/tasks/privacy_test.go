package tasks_test

import (
	"fmt"
	"net/http"
	"testing"
)

func TestTaskRoutes_PrivateAndScoped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	_, otherKey := f.s.MakeMember(t, "noa")
	f.s.ConnectAccount(t, otherKey, "claude-code", "api_key", "theirs")
	readPAT := f.s.CreatePAT(t, f.memberKey, "tasks:read")
	drivePAT := f.s.CreatePAT(t, f.memberKey, "tasks:drive")

	// A failed task, to retry; an idle one; and a working one holding a
	// queued message, which every refused call is made against.
	f.eng.FailStart("no room for the container")
	failed := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	f.waitState(t, failed, "failed")
	f.eng.Clear()
	idle := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
	f.waitState(t, idle, "idle")
	busy := f.create(t, f.memberKey, taskBody("web", "sleep 30", nil)).Number
	f.waitState(t, busy, "working")
	queued := f.sendMessage(t, busy, "later", "queue")

	type route struct {
		method, path string
		body         any
		write        bool
	}
	routes := func(n int64, messageID string) []route {
		return []route{
			{http.MethodGet, taskPath(n), nil, false},
			{http.MethodGet, taskPath(n, "transcript"), nil, false},
			{http.MethodGet, messagesPath(n), nil, false},
			{http.MethodPost, messagesPath(n), map[string]any{"text": "hello"}, true},
			{http.MethodDelete, messagesPath(n, messageID), nil, true},
			{http.MethodPost, taskPath(n, "retry"), nil, true},
			{http.MethodPost, taskPath(n, "setup"), nil, true},
			{http.MethodPost, taskPath(n, "archive"), nil, true},
		}
	}

	// What a refused call could change of the task.
	snapshot := func() string {
		t.Helper()
		v := f.get(t, f.memberKey, busy)
		var archived string
		if v.ArchivedAt != nil {
			archived = *v.ArchivedAt
		}
		var msgs []string
		rows, err := f.s.DB().SqlDB.Query(
			`SELECT m.id, m.state FROM outpost_messages m JOIN outpost_tasks t ON t.id = m.task_id WHERE t.number = ? ORDER BY m.rowid`, busy)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, state string
			if err := rows.Scan(&id, &state); err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, id+"="+state)
		}
		return fmt.Sprintf("state %s, failure %v, archived %q, scripts %v, messages %v, user events %d, setup runs %d, containers %d, tasks %d",
			v.State, v.Failure, archived, v.Scripts, msgs, len(ofKind(f.storedEvents(t, busy), "user")),
			len(f.scriptExecs(busy, setupPath)), len(f.containersOf(busy)), f.countTasks(t))
	}
	before := snapshot()

	for _, caller := range []struct {
		name, credential string
		refuses          func(route) bool
		status           int
		message          string
	}{
		{"another member", otherKey, func(route) bool { return true }, http.StatusNotFound, "task not found"},
		{"the owner's PAT with tasks:read only", readPAT, func(r route) bool { return r.write }, http.StatusForbidden, "insufficient permissions"},
		{"the owner's PAT with tasks:drive only", drivePAT, func(r route) bool { return !r.write }, http.StatusForbidden, "insufficient permissions"},
	} {
		for _, r := range routes(busy, queued.ID) {
			if !caller.refuses(r) {
				continue
			}
			got := f.s.Do(t, r.method, r.path, caller.credential, r.body)
			if got.Status != caller.status || got.ErrorMessage() != caller.message {
				t.Errorf("%s: %s %s answered %d %q, want %d %q", caller.name, r.method, r.path, got.Status, got.ErrorMessage(), caller.status, caller.message)
			}
		}
	}
	tasks := f.countTasks(t)
	if r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", readPAT, taskBody("web", "hi", nil)); r.Status != http.StatusForbidden || r.ErrorMessage() != "insufficient permissions" {
		t.Errorf("POST /api/v1/tasks with tasks:read only answered %d %q, want 403 \"insufficient permissions\"", r.Status, r.ErrorMessage())
	}
	if got := f.countTasks(t); got != tasks {
		t.Errorf("a refused create left %d tasks, want %d", got, tasks)
	}
	if after := snapshot(); after != before {
		t.Errorf("the refused calls changed the task:\nbefore %s\nafter  %s", before, after)
	}

	r := f.s.Do(t, http.MethodGet, "/api/v1/tasks", otherKey, nil)
	var list struct {
		Tasks []view `json:"tasks"`
	}
	if r.Status == http.StatusOK {
		r.JSON(t, &list)
	}
	if r.Status != http.StatusOK || list.Tasks == nil || len(list.Tasks) != 0 {
		t.Errorf("GET /api/v1/tasks as another member answered %d %s, want 200 {tasks: []}", r.Status, r.Body)
	}

	// The owner's PAT holding a route's own scope is served: each route is
	// called on a task it applies to.
	for _, c := range []struct {
		route
		status int
	}{
		{route{http.MethodGet, "/api/v1/tasks", nil, false}, http.StatusOK},
		{routes(busy, "")[0], http.StatusOK},
		{routes(busy, "")[1], http.StatusOK},
		{routes(busy, "")[2], http.StatusOK},
		{routes(busy, queued.ID)[4], http.StatusNoContent},
		{routes(idle, "")[6], http.StatusAccepted},
		{routes(idle, "")[3], http.StatusCreated},
		{routes(failed, "")[5], http.StatusAccepted},
		{routes(busy, "")[7], http.StatusOK},
		{route{http.MethodPost, "/api/v1/tasks", taskBody("web", "hi", nil), true}, http.StatusCreated},
	} {
		credential := readPAT
		if c.write {
			credential = drivePAT
		}
		if got := f.s.Do(t, c.method, c.path, credential, c.body); got.Status != c.status {
			t.Errorf("the owner's PAT: %s %s answered %d %s, want %d", c.method, c.path, got.Status, got.Body, c.status)
		}
	}
}
