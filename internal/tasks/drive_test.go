package tasks_test

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// transcriptOf reads task n's whole transcript through the owner's key.
func (s *shared) transcriptOf(t *testing.T, n int64) []event {
	t.Helper()
	var out []event
	after := int64(0)
	for {
		r := s.Do(t, http.MethodGet, taskPath(n, "transcript")+"?limit=500&after="+strconv.FormatInt(after, 10), s.A.Key, nil)
		if r.Status != http.StatusOK {
			t.Fatalf("reading the transcript of task %d: status %d: %s", n, r.Status, r.Body)
		}
		var p page
		r.JSON(t, &p)
		out = append(out, p.Events...)
		if p.NextAfter == nil {
			return out
		}
		after = *p.NextAfter
	}
}

// waitEcho waits until task n's agent echoed the text and the task is idle.
func (s *shared) waitEcho(t *testing.T, n int64, text string) {
	t.Helper()
	eventually(t, "the agent's echo of "+text, func() bool { return hasAgentText(s.transcriptOf(t, n), "echo: "+text) })
	s.WaitState(t, n, "idle")
}

// agentExecs is every exec of the agent's CLI in task n's containers.
func (s *shared) agentExecs(n int64) []enginetest.ExecRecord {
	ids := map[string]bool{}
	for _, c := range s.Local.Containers() {
		if c.Name == tasks.ContainerName(n) {
			ids[c.ID] = true
		}
	}
	var out []enginetest.ExecRecord
	for _, e := range s.Local.Execs() {
		if ids[e.ContainerID] && len(e.Cmd) > 0 && e.Cmd[0] == "claude" && slices.Contains(e.Cmd, "stream-json") {
			out = append(out, e)
		}
	}
	return out
}

// turnBefore is the turn event that starts the turn of the user event
// holding text: the last turn event before it.
func turnBefore(t *testing.T, evs []event, text string) event {
	t.Helper()
	var turn *event
	for i, e := range evs {
		switch {
		case e.Kind == "turn":
			turn = &evs[i]
		case e.Kind == "user" && e.Data["text"] == text:
			if turn == nil {
				t.Fatalf("no turn event before the user event %q", text)
			}
			return *turn
		}
	}
	t.Fatalf("no user event %q", text)
	return event{}
}

// checkTurn checks a turn event: by the member (id "" for none), on the
// account.
func checkTurn(t *testing.T, e event, byID, byName, accountID, kind string, team bool) {
	t.Helper()
	by, _ := e.Data["by"].(map[string]any)
	account, _ := e.Data["account"].(map[string]any)
	switch {
	case byID == "" && e.Data["by"] != nil:
		t.Fatalf("the turn %v is by someone, want by null", e.Data)
	case byID != "" && (by["id"] != byID || by["username"] != byName):
		t.Fatalf("the turn %v is not by %s", e.Data, byName)
	case account["id"] != accountID || account["kind"] != kind || account["team"] != team:
		t.Fatalf("the turn %v does not run on account %s (%s, team %v)", e.Data, accountID, kind, team)
	}
}

func TestDrive_TurnOnDriversAccount(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	s.SetSecret(t, s.A.Key, "/api/v1/me/secrets", "A_SECRET", "a-secret")
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	s.grant(t, n, s.B.ID, "driver")

	s.SendMessage(t, s.B.Key, n, "hi", "")
	s.waitEcho(t, n, "hi")
	execs := s.agentExecs(n)
	last := execs[len(execs)-1]
	if len(execs) != 2 || !slices.Contains(last.Cmd, "--resume") {
		t.Fatalf("the agent was not restarted with --resume for b's turn: %d execs, the last %q", len(execs), last.Cmd)
	}
	// The agent holds its credential's placeholder; the proxy answers it
	// with the account of the turn.
	if got, _ := s.Tasks().Credential(context.Background(), n, "ANTHROPIC_API_KEY"); last.Env["ANTHROPIC_API_KEY"] != "outpost:credential:ANTHROPIC_API_KEY" ||
		got != servertest.AccountCredential("b-key") || last.Env["A_SECRET"] != "a-secret" {
		t.Fatalf("b's turn ran with ANTHROPIC_API_KEY %q answered %q and A_SECRET %q", last.Env["ANTHROPIC_API_KEY"], got, last.Env["A_SECRET"])
	}
	evs := s.transcriptOf(t, n)
	checkTurn(t, turnBefore(t, evs, "say 1"), "", "", s.A.Account.ID, "api_key", false)
	checkTurn(t, turnBefore(t, evs, "hi"), s.B.ID, "b", s.B.Account.ID, "api_key", false)

	s.SendMessage(t, s.A.Key, n, "again", "")
	s.waitEcho(t, n, "again")
	execs = s.agentExecs(n)
	got, _ := s.Tasks().Credential(context.Background(), n, "ANTHROPIC_API_KEY")
	if last = execs[len(execs)-1]; len(execs) != 3 || got != servertest.AccountCredential("a-key") {
		t.Fatalf("a's turn after b's: %d execs, ANTHROPIC_API_KEY answered %q", len(execs), got)
	}
	checkTurn(t, turnBefore(t, s.transcriptOf(t, n), "again"), s.A.ID, "a", s.A.Account.ID, "api_key", false)

	// Outpost's own message runs on the owner's account.
	if err := tasks.SendSystem(tasks.WithRunner(context.Background(), s.Tasks()), n, "time to check in", "a check-in"); err != nil {
		t.Fatal(err)
	}
	s.waitEcho(t, n, "time to check in")
	checkTurn(t, turnBefore(t, s.transcriptOf(t, n), "time to check in"), "", "", s.A.Account.ID, "api_key", false)

	// So does a Driver's answer to the owner's request.
	r := s.Do(t, http.MethodPost, taskPath(n, "requests"), s.A.Key, map[string]any{"kind": "confirm", "question": "Go on?"})
	var req struct {
		ID string `json:"id"`
	}
	r.JSON(t, &req)
	if r := s.Do(t, http.MethodPost, "/api/v1/requests/"+req.ID+"/answer", s.B.Key, map[string]any{"answer": "yes"}); r.Status != http.StatusOK {
		t.Fatalf("b answering a's request: status %d: %s", r.Status, r.Body)
	}
	s.waitEcho(t, n, `Answer to "Go on?": yes`)
	turn := turnBefore(t, s.transcriptOf(t, n), `Answer to "Go on?": yes`)
	if account, _ := turn.Data["account"].(map[string]any); account["id"] != s.A.Account.ID {
		t.Fatalf("b's answer ran on %v, want a's account", turn.Data)
	}

	// A Driver's comment runs on the Driver's account.
	s.comment(t, s.B.Key, n, "a.go", 1, "look")
	s.waitEcho(t, n, "Review comment on a.go:1: look")
	checkTurn(t, turnBefore(t, s.transcriptOf(t, n), "Review comment on a.go:1: look"), s.B.ID, "b", s.B.Account.ID, "api_key", false)

	// A Driver's note runs, at the next session, on the owner's.
	s.note(t, s.B.Key, n, "from b")
	s.putToSleep(t, n)
	s.SendMessage(t, s.A.Key, n, "wake", "")
	s.waitEcho(t, n, "wake")
	checkTurn(t, turnBefore(t, s.transcriptOf(t, n), notesHeader+"\n- b: from b"), "", "", s.A.Account.ID, "api_key", false)

	// A Driver with no account cannot comment.
	s.grant(t, n, s.D.ID, "driver")
	if r := s.Do(t, http.MethodPost, taskPath(n, "comments"), s.D.Key, map[string]any{"path": "a.go", "line": 1, "text": "x"}); r.Status != http.StatusConflict ||
		r.ErrorMessage() != "connect an account for claude-code" {
		t.Fatalf("a comment by a Driver with no account: status %d: %s", r.Status, r.Body)
	}

	// A Driver with no account of their own drives on a team key.
	key := s.AddTeamKey(t, s.Admin.Key, "claude-code", "shared")
	s.SendMessage(t, s.D.Key, n, "from d", "")
	s.waitEcho(t, n, "from d")
	checkTurn(t, turnBefore(t, s.transcriptOf(t, n), "from d"), s.D.ID, "d", key.ID, "api_key", true)
	execs = s.agentExecs(n)
	if got, _ := s.Tasks().Credential(context.Background(), n, "ANTHROPIC_API_KEY"); got != servertest.TeamKeyCredential("claude-code", "shared") {
		t.Fatalf("d's turn ran with %q, want the team key", got)
	}
}

func TestDrive_NoAccount(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	s.grant(t, s.n, s.D.ID, "driver")
	count := func() int {
		var messages, comments int
		if err := s.DB().SqlDB.QueryRow(`SELECT (SELECT COUNT(*) FROM outpost_messages), (SELECT COUNT(*) FROM outpost_task_comments)`).
			Scan(&messages, &comments); err != nil {
			t.Fatal(err)
		}
		return messages*1000 + comments
	}
	before := count()
	r := s.Do(t, http.MethodPost, taskPath(s.n, "messages"), s.D.Key, map[string]any{"text": "hello"})
	if r.Status != http.StatusConflict || r.ErrorMessage() != "connect an account for claude-code" {
		t.Fatalf("a message by a Driver with no account: status %d: %s", r.Status, r.Body)
	}
	r = s.Do(t, http.MethodPost, taskPath(s.n, "comments"), s.D.Key, map[string]any{"path": "a.go", "line": 1, "text": "hello"})
	if r.Status != http.StatusConflict || r.ErrorMessage() != "connect an account for claude-code" {
		t.Fatalf("a comment by a Driver with no account: status %d: %s", r.Status, r.Body)
	}
	if after := count(); after != before {
		t.Fatalf("messages and comments stored: %d, want %d (messages × 1000 + comments)", after, before)
	}
}

// messageState reads the state of message id.
func (s *shared) messageState(t *testing.T, id string) string {
	t.Helper()
	var state string
	if err := s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_messages WHERE id = ?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestDrive_RevokeCancelsQueue(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	for _, tc := range []struct {
		name   string
		setup  func(n int64)
		revoke func(n int64)
	}{
		{"grant removed", func(n int64) { s.grant(t, n, s.B.ID, "driver") }, func(n int64) { s.grant(t, n, s.B.ID, "") }},
		{"grant lowered", func(n int64) { s.grant(t, n, s.B.ID, "driver") }, func(n int64) { s.grant(t, n, s.B.ID, "watcher") }},
		{"general lowered", func(n int64) {
			s.setGeneral(t, n, "team_drive")
			s.grant(t, n, s.C.ID, "driver")
		}, func(n int64) { s.setGeneral(t, n, "team_watch") }},
	} {
		n := s.CreateTask(t, s.A.Key, "say 1")
		s.WaitState(t, n, "idle")
		tc.setup(n)
		s.SendMessage(t, s.A.Key, n, "sleep 2", "")
		s.WaitState(t, n, "working")
		b1, _ := s.SendMessage(t, s.B.Key, n, "b1", "queue")
		b2, _ := s.SendMessage(t, s.B.Key, n, "b2", "queue")
		a1, _ := s.SendMessage(t, s.A.Key, n, "a1", "queue")
		var c1 string
		if tc.name == "general lowered" {
			c1, _ = s.SendMessage(t, s.C.Key, n, "c1", "queue")
		}
		tc.revoke(n)
		if got := []string{s.messageState(t, b1), s.messageState(t, b2), s.State(t, n)}; !slices.Equal(got, []string{"cancelled", "cancelled", "working"}) {
			t.Fatalf("%s: b1, b2 and the task are %v, want cancelled, cancelled and still working", tc.name, got)
		}
		s.waitEcho(t, n, "a1")
		evs := s.transcriptOf(t, n)
		if hasAgentText(evs, "echo: b1") || hasAgentText(evs, "echo: b2") || s.messageState(t, a1) != "delivered" {
			t.Fatalf("%s: a cancelled message was delivered, or a1 was not", tc.name)
		}
		if c1 != "" {
			s.waitEcho(t, n, "c1")
		}
	}
}

func TestDrive_Stop(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "sleep 30")
	s.WaitState(t, n, "working")
	s.grant(t, n, s.B.ID, "driver")
	q1, _ := s.SendMessage(t, s.B.Key, n, "q1", "queue")
	started := time.Now()
	r := s.Do(t, http.MethodPost, taskPath(n, "stop"), s.B.Key, nil)
	var v view
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.State != "idle" || time.Since(started) > 10*time.Second {
		t.Fatalf("stopping as a Driver: status %d after %v: %s", r.Status, time.Since(started), r.Body)
	}
	evs := s.transcriptOf(t, n)
	var notices []string
	for _, e := range ofKind(evs, "notice") {
		text, _ := e.Data["text"].(string)
		notices = append(notices, text)
	}
	if !slices.Contains(notices, "stopped by b") || slices.Contains(notices, "the agent exited without a result") {
		t.Fatalf("the notices after the stop: %q", notices)
	}
	time.Sleep(5 * time.Second)
	if got := s.messageState(t, q1); got != "queued" || s.State(t, n) != "idle" {
		t.Fatalf("5 s after the stop q1 is %s and the task %s, want queued and idle", got, s.State(t, n))
	}
	s.SendMessage(t, s.A.Key, n, "go", "")
	s.waitEcho(t, n, "go")
	var users []string
	for _, e := range ofKind(s.transcriptOf(t, n), "user") {
		text, _ := e.Data["text"].(string)
		users = append(users, text)
	}
	if !slices.Equal(users[len(users)-2:], []string{"q1", "go"}) || !hasAgentText(s.transcriptOf(t, n), "echo: q1") {
		t.Fatalf("the turns after the stop: %q, want q1 then go", users)
	}
	if r := s.Do(t, http.MethodPost, taskPath(n, "stop"), s.A.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "no turn is running" {
		t.Fatalf("stopping an idle task: status %d: %s", r.Status, r.Body)
	}
}

func TestDrive_Answers(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	s.grant(t, s.n, s.B.ID, "driver")
	s.grant(t, s.n, s.C.ID, "watcher")
	ask := func(body map[string]any) (id, to string) {
		t.Helper()
		r := s.Do(t, http.MethodPost, taskPath(s.n, "requests"), s.A.Key, body)
		var v struct {
			ID string `json:"id"`
			To struct {
				Username string `json:"username"`
			} `json:"to"`
		}
		r.JSON(t, &v)
		if r.Status != http.StatusCreated {
			t.Fatalf("asking: status %d: %s", r.Status, r.Body)
		}
		return v.ID, v.To.Username
	}
	answered := func(r *servertest.Response) string {
		var v struct {
			AnsweredBy struct {
				ID string `json:"id"`
			} `json:"answered_by"`
		}
		r.JSON(t, &v)
		return v.AnsweredBy.ID
	}

	id, _ := ask(map[string]any{"kind": "confirm", "question": "Ship it?"})
	if r := s.Do(t, http.MethodPost, "/api/v1/requests/"+id+"/answer", s.C.Key, map[string]any{"answer": "yes"}); r.Status != http.StatusForbidden ||
		r.ErrorMessage() != "this request is addressed to a" {
		t.Fatalf("a Watcher answering: status %d: %s", r.Status, r.Body)
	}
	r := s.Do(t, http.MethodPost, "/api/v1/requests/"+id+"/answer", s.B.Key, map[string]any{"answer": "yes"})
	if r.Status != http.StatusOK || answered(r) != s.B.ID {
		t.Fatalf("a Driver answering the owner's request: status %d: %s", r.Status, r.Body)
	}
	if _, to := ask(map[string]any{"kind": "confirm", "question": "Yours?", "to": "b"}); to != "b" {
		t.Fatalf("a request to a Driver is addressed to %q", to)
	}

	decide := func(kind, to string) string {
		t.Helper()
		var d decisions.Decision
		err := events.WithTx(context.Background(), s.DB().SqlDB, func(tx *sql.Tx) error {
			var err error
			d, err = decisions.Create(context.Background(), tx, decisions.New{Kind: kind, TaskNumber: s.n, Title: "Decide " + kind, To: to})
			return err
		})
		if err != nil {
			t.Fatalf("creating a %s decision: %v", kind, err)
		}
		return d.ID
	}
	plan := decide("plan", "") // a plan goes to the task's owner
	if r := s.Do(t, http.MethodGet, "/api/v1/decisions/"+plan, s.B.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("a Driver reading the owner's decision: status %d: %s", r.Status, r.Body)
	}
	r = s.Do(t, http.MethodPost, "/api/v1/decisions/"+plan+"/answer", s.B.Key, map[string]any{"option": "approve"})
	if r.Status != http.StatusOK || answered(r) != s.B.ID {
		t.Fatalf("a Driver answering the owner's plan: status %d: %s", r.Status, r.Body)
	}
	for _, tc := range []struct{ to, message string }{
		{s.A.ID, "only the addressee can answer an approval"},
		{s.C.ID, "this decision is addressed to c"},
	} {
		id := decide("approval", tc.to)
		if r := s.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", s.B.Key, map[string]any{"option": "approve"}); r.Status != http.StatusForbidden ||
			r.ErrorMessage() != tc.message {
			t.Fatalf("a Driver answering an approval to %s: status %d: %s", tc.to, r.Status, r.Body)
		}
	}
}
