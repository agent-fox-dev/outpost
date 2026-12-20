package events_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// checkTypes fails the test unless the events have exactly the types.
func checkTypes(t *testing.T, what string, got []stored, want ...string) {
	t.Helper()
	if !slices.Equal(types(got), want) {
		t.Fatalf("%s: events %v, want %v", what, types(got), want)
	}
}

func TestPublish_OneEventPerChange(t *testing.T) {
	s := servertest.NewSessions(t)
	wsID := s.WorkspaceID(t)

	// Creating a task: task.created, then the runner's state changes and
	// the start's transcript events up to the task going idle.
	n0 := newest(t, s.Server)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	created := after(t, s.Server, n0)
	if len(created) == 0 || created[0].Type != events.TaskCreated {
		t.Fatalf("creating a task: events %v, want task.created first", types(created))
	}
	c := created[0]
	ws, _ := c.Data["workspace"].(map[string]any)
	if c.TaskNumber.Int64 != n || c.Data["number"] != float64(n) || c.Data["title"] != "say 1" ||
		ws["id"] != wsID || ws["name"] != s.Workspace {
		t.Errorf("task.created: task %v data %v", c.TaskNumber, c.Data)
	}
	var lastState stored
	var sawUser bool
	for _, e := range created[1:] {
		switch e.Type {
		case events.TaskState:
			lastState = e
		case events.TaskTranscript:
			if e.Data["kind"] == agent.KindUser {
				sawUser = true
				d, _ := e.Data["data"].(map[string]any)
				if e.Data["author"] != s.A.ID || d["text"] != "say 1" || e.Data["seq"] == nil {
					t.Errorf("the prompt's task.transcript: %v", e.Data)
				}
			}
		default:
			t.Errorf("creating a task: unexpected %s event %v", e.Type, e.Data)
		}
		if e.TaskNumber.Int64 != n {
			t.Errorf("event %d of task %d", e.ID, e.TaskNumber.Int64)
		}
	}
	if !sawUser {
		t.Error("no task.transcript of the prompt")
	}
	// The task reaching idle.
	if lastState.Data["from"] != "working" || lastState.Data["to"] != "idle" {
		t.Errorf("the last task.state: %v, want working to idle", lastState.Data)
	}
	for _, e := range created {
		if !servertest.MillisUTC.MatchString(e.At) {
			t.Errorf("event %d at %q, want RFC 3339 UTC with milliseconds", e.ID, e.At)
		}
	}

	// A message queued to a working task, withdrawn; another delivered at
	// the end of the turn.
	busy := s.CreateTask(t, s.A.Key, "sleep 3")
	s.WaitState(t, busy, "working")
	n1 := newest(t, s.Server)
	q, state := s.SendMessage(t, s.A.Key, busy, "say 1", "")
	if state != "queued" {
		t.Fatalf("the message is %s, want queued", state)
	}
	got := after(t, s.Server, n1)
	checkTypes(t, "queueing a message", got, events.TaskMessage)
	if got[0].Data["id"] != q || got[0].Data["state"] != "queued" {
		t.Errorf("queueing a message: %v", got[0].Data)
	}
	n2 := newest(t, s.Server)
	if r := s.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/tasks/%d/messages/%s", busy, q), s.A.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("withdrawing: status %d: %s", r.Status, r.Body)
	}
	got = after(t, s.Server, n2)
	checkTypes(t, "withdrawing a message", got, events.TaskMessage)
	if got[0].Data["id"] != q || got[0].Data["state"] != "withdrawn" {
		t.Errorf("withdrawing a message: %v", got[0].Data)
	}
	d, _ := s.SendMessage(t, s.A.Key, busy, "say 1", "")
	s.WaitState(t, busy, "idle")
	eventually(t, "the queued message's delivery", func() bool {
		for _, e := range after(t, s.Server, n2) {
			if e.Type == events.TaskMessage && e.Data["id"] == d && e.Data["state"] == "delivered" {
				return true
			}
		}
		return false
	})

	// Archiving a task with a queued message: the message cancelled, then
	// task.archived, and no task.state.
	gone := s.CreateTask(t, s.A.Key, "sleep 3")
	s.WaitState(t, gone, "working")
	g, _ := s.SendMessage(t, s.A.Key, gone, "say 1", "")
	n3 := newest(t, s.Server)
	if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", gone), s.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	got = after(t, s.Server, n3)
	checkTypes(t, "archiving a task", got, events.TaskMessage, events.TaskArchived)
	if got[0].Data["id"] != g || got[0].Data["state"] != "cancelled" {
		t.Errorf("archiving: the message's event %v", got[0].Data)
	}
	if got[1].Data["number"] != float64(gone) || got[1].Data["from"] != "working" {
		t.Errorf("task.archived: %v", got[1].Data)
	}

	// A recheck turning the workspace red: workspace.state, then a
	// notification for each of the three members.
	n4 := newest(t, s.Server)
	s.TurnWorkspaceRed(t)
	got = after(t, s.Server, n4)
	checkTypes(t, "a recheck turning the workspace red", got, events.WorkspaceState,
		"notification.workspace_red", "notification.workspace_red", "notification.workspace_red")
	w := got[0]
	if w.WorkspaceID.String != wsID || w.Data["workspace_id"] != wsID || w.Data["from"] != "green" ||
		w.Data["to"] != "red" || w.Data["reason"] == "" || w.Data["reason"] == nil {
		t.Errorf("workspace.state: %v %v", w.WorkspaceID, w.Data)
	}
	s.TurnWorkspaceGreen(t)

	// Without the events table, no change is stored: a change and its
	// event commit together.
	db := s.DB().SqlDB
	if _, err := db.Exec(`ALTER TABLE outpost_events RENAME TO outpost_events_away`); err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			if _, err := db.Exec(`ALTER TABLE outpost_events_away RENAME TO outpost_events`); err != nil {
				t.Fatal(err)
			}
		}
	}
	defer restore()
	count := func(query string, args ...any) int {
		var c int
		if err := db.QueryRow(query, args...).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	messages := count(`SELECT COUNT(*) FROM outpost_messages`)
	if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/messages", n), s.A.Key, map[string]any{"text": "say 1"}); r.Status != http.StatusInternalServerError {
		t.Errorf("a message without the events table: status %d: %s", r.Status, r.Body)
	}
	if got := count(`SELECT COUNT(*) FROM outpost_messages`); got != messages {
		t.Errorf("a message without the events table: %d messages stored, want %d", got, messages)
	}
	if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", n), s.A.Key, nil); r.Status != http.StatusInternalServerError {
		t.Errorf("an archive without the events table: status %d: %s", r.Status, r.Body)
	}
	if st := s.State(t, n); st != "idle" {
		t.Errorf("an archive without the events table left the task %s, want idle", st)
	}
	path := "/api/v1/workspaces/" + s.Workspace
	if r := s.Do(t, http.MethodPatch, path, s.Admin.Key, map[string]any{"health_command": "false"}); r.Status != http.StatusOK {
		t.Fatalf("changing the health command: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, path+"/recheck", s.Admin.Key, nil); r.Status != http.StatusInternalServerError {
		t.Errorf("a recheck without the events table: status %d: %s", r.Status, r.Body)
	}
	var wsState string
	if err := db.QueryRow(`SELECT state FROM outpost_workspaces WHERE id = ?`, wsID).Scan(&wsState); err != nil || wsState != "green" {
		t.Errorf("a recheck without the events table left the workspace %q (%v), want green", wsState, err)
	}
	taskRows := count(`SELECT COUNT(*) FROM outpost_tasks`)
	r := s.Do(t, http.MethodPost, "/api/v1/tasks", s.A.Key, map[string]any{
		"workspace": s.Workspace, "agent": "claude-code", "model": "sonnet", "prompt": "say 1",
	})
	if r.Status != http.StatusInternalServerError {
		t.Errorf("a create without the events table: status %d: %s", r.Status, r.Body)
	}
	if got := count(`SELECT COUNT(*) FROM outpost_tasks`); got != taskRows {
		t.Errorf("a create without the events table: %d tasks stored, want %d", got, taskRows)
	}
	rows := count(`SELECT COUNT(*) FROM outpost_transcript`)
	var taskID string
	if err := s.DB().SqlDB.QueryRow(`SELECT id FROM outpost_tasks WHERE number = ?`, n).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.AppendEvent(context.Background(), s.DB().SqlDB, taskID, agent.KindNotice, "", map[string]any{"text": "hello"}); err == nil {
		t.Error("a transcript append without the events table: no error")
	}
	if got := count(`SELECT COUNT(*) FROM outpost_transcript`); got != rows {
		t.Errorf("a transcript append without the events table: %d transcript rows, want %d", got, rows)
	}
	restore()
}

func TestPublish_OrderUnderConcurrency(t *testing.T) {
	s := servertest.NewSessions(t)
	rapid.Check(t, func(rt *rapid.T) {
		var tasks []int64
		for range rapid.IntRange(2, 4).Draw(rt, "tasks") {
			tasks = append(tasks, s.CreateTask(t, s.A.Key, "sleep 0.3"))
		}
		ops := rapid.SliceOfN(rapid.IntRange(0, 3), 5, 30).Draw(rt, "ops")
		targets := rapid.SliceOfN(rapid.IntRange(0, len(tasks)-1), len(ops), len(ops)).Draw(rt, "targets")
		workers := rapid.IntRange(1, 4).Draw(rt, "workers")
		var mu sync.Mutex
		sent := map[int64][]string{}
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := w; i < len(ops); i += workers {
					n := tasks[targets[i]]
					switch ops[i] {
					case 0, 1:
						r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/messages", n), s.A.Key, map[string]any{"text": "say 1"})
						var m struct {
							ID string `json:"id"`
						}
						if r.Status == http.StatusCreated {
							r.JSON(t, &m)
							mu.Lock()
							sent[n] = append(sent[n], m.ID)
							mu.Unlock()
						}
						if ops[i] == 1 && m.ID != "" {
							s.Do(t, http.MethodDelete, fmt.Sprintf("/api/v1/tasks/%d/messages/%s", n, m.ID), s.A.Key, nil)
						}
					case 2:
						s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", n), s.A.Key, nil)
					case 3:
						cmd := "false"
						if i%2 == 0 {
							cmd = "true"
						}
						path := "/api/v1/workspaces/" + s.Workspace
						s.Do(t, http.MethodPatch, path, s.Admin.Key, map[string]any{"health_command": cmd})
						s.Do(t, http.MethodPost, path+"/recheck", s.Admin.Key, nil)
					}
				}
			}()
		}
		wg.Wait()
		for _, n := range tasks {
			eventually(t, fmt.Sprintf("task %d settling", n), func() bool {
				st := s.State(t, n)
				return st == "idle" || st == "archived" || st == "failed"
			})
		}
		eventually(t, "no message queued to an idle task", func() bool {
			var c int
			_ = s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_messages m JOIN outpost_tasks t ON t.id = m.task_id
				WHERE m.state = 'queued' AND t.state != 'archived'`).Scan(&c)
			return c == 0
		})

		all := after(t, s.Server, 0)
		for i := 1; i < len(all); i++ {
			if all[i].ID <= all[i-1].ID {
				rt.Fatalf("ids out of order: %d after %d", all[i].ID, all[i-1].ID)
			}
		}
		for _, n := range tasks {
			var seqs []float64
			var states []string
			var archivedFrom any
			msgStates := map[any][]string{}
			for _, e := range all {
				if e.TaskNumber.Int64 != n || !e.TaskNumber.Valid {
					continue
				}
				switch e.Type {
				case events.TaskTranscript:
					seqs = append(seqs, e.Data["seq"].(float64))
				case events.TaskState:
					if len(states) > 0 && states[len(states)-1] != e.Data["from"] {
						rt.Fatalf("task %d: task.state from %v after a change to %s", n, e.Data["from"], states[len(states)-1])
					}
					if len(states) == 0 {
						states = append(states, e.Data["from"].(string))
					}
					states = append(states, e.Data["to"].(string))
				case events.TaskArchived:
					archivedFrom = e.Data["from"]
				case events.TaskMessage:
					msgStates[e.Data["id"]] = append(msgStates[e.Data["id"]], e.Data["state"].(string))
				}
			}
			for i := 1; i < len(seqs); i++ {
				if seqs[i] <= seqs[i-1] {
					rt.Fatalf("task %d: transcript seq %v after %v", n, seqs[i], seqs[i-1])
				}
			}
			current := s.State(t, n)
			last := states[len(states)-1]
			if current == "archived" {
				if archivedFrom != last {
					rt.Fatalf("task %d: archived from %v, last task.state to %s", n, archivedFrom, last)
				}
			} else if last != current {
				rt.Fatalf("task %d: last task.state to %s, the task is %s", n, last, current)
			}
			for _, id := range sent[n] {
				got := msgStates[id]
				var want string
				if err := s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_messages WHERE id = ?`, id).Scan(&want); err != nil {
					rt.Fatal(err)
				}
				if len(got) == 0 || got[0] != "queued" || got[len(got)-1] != want {
					rt.Fatalf("message %s: events %v, stored %s", id, got, want)
				}
				for i := 1; i < len(got); i++ {
					if got[i] == got[i-1] {
						rt.Fatalf("message %s: events %v repeat a state", id, got)
					}
				}
			}
		}
	})
}
