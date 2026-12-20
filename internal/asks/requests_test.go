package asks_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// fixture is a server with members ada (A, the owner of task 1 on a Git
// workspace) and bob (B), its clock, and task 1's session token.
type fixture struct {
	*servertest.Sessions
	clock *servertest.Clock
	n     int64
	tok   string
}

// newFixture starts the server and runs task 1 to its first idle.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	clock := servertest.NewClock()
	s := servertest.NewSessions(t, servertest.WithClock(clock), servertest.WithOptions(func(o *server.Options) {
		o.NotifyTick = 50 * time.Millisecond
		o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
	}))
	f := &fixture{Sessions: s, clock: clock}
	f.n = s.CreateTask(t, s.A.Key, "hello")
	s.WaitState(t, f.n, "idle")
	f.tok = f.token(t, f.n)
	return f
}

// home is task n's home directory on the local engine.
func (f *fixture) home(n int64) string {
	return filepath.Join(f.Local.VolumeDir(fmt.Sprintf("outpost-task-%d", n)), "home")
}

// token reads task n's session token.
func (f *fixture) token(t *testing.T, n int64) string {
	t.Helper()
	var tok string
	eventually(t, "the session token", func() bool {
		b, err := os.ReadFile(filepath.Join(f.home(n), ".outpost", "token"))
		tok = strings.TrimSpace(string(b))
		return err == nil && tok != ""
	})
	return tok
}

// requestView is a request as the API answers it.
type requestView struct {
	ID         string   `json:"id"`
	TaskNumber int64    `json:"task_number"`
	Kind       string   `json:"kind"`
	Question   string   `json:"question"`
	Options    []string `json:"options"`
	To         struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"to"`
	State      string `json:"state"`
	CreatedAt  string `json:"created_at"`
	Answer     string `json:"answer"`
	AnsweredBy *struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"answered_by"`
	AnsweredAt *string `json:"answered_at"`
}

// ask posts a request to task n with the credential.
func (f *fixture) ask(t *testing.T, credential string, n int64, body map[string]any) *servertest.Response {
	t.Helper()
	return f.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/requests", n), credential, body)
}

// asked posts a request with the session token and fails the test unless
// it is created.
func (f *fixture) asked(t *testing.T, body map[string]any) requestView {
	t.Helper()
	r := f.ask(t, f.tok, f.n, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("asking %v: status %d: %s", body, r.Status, r.Body)
	}
	var v requestView
	r.JSON(t, &v)
	return v
}

// answer answers the request with the credential.
func (f *fixture) answer(t *testing.T, credential, id, answer string) *servertest.Response {
	t.Helper()
	return f.Do(t, http.MethodPost, "/api/v1/requests/"+id+"/answer", credential, map[string]any{"answer": answer})
}

// notices are task n's notice texts, in order, read from the database.
func (f *fixture) notices(t *testing.T, n int64) []string {
	t.Helper()
	return f.transcriptOf(t, n, "notice")
}

// transcriptOf is the text of task n's transcript entries of the kind.
func (f *fixture) transcriptOf(t *testing.T, n int64, kind string) []string {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT tr.data FROM outpost_transcript tr JOIN outpost_tasks tk ON tk.id = tr.task_id
		WHERE tk.number = ? AND tr.kind = ? ORDER BY tr.seq`, n, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var d struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(raw), &d)
		out = append(out, d.Text)
	}
	return out
}

// count counts the rows of the query.
func (f *fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.DB().SqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// mcpCall calls the MCP tool with the credential and answers its result's
// text and whether it is an error.
func (f *fixture) mcpCall(t *testing.T, credential, tool string, args map[string]any) (string, bool) {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/mcp", credential, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args},
	})
	var a struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	r.JSON(t, &a)
	if r.Status != http.StatusOK || len(a.Result.Content) != 1 {
		t.Fatalf("tools/call %s: status %d: %s", tool, r.Status, r.Body)
	}
	return a.Result.Content[0].Text, a.Result.IsError
}

// putToSleep moves the clock past every limit and runs the sleep check.
func (f *fixture) putToSleep(t *testing.T, n int64) {
	t.Helper()
	f.clock.Advance(31 * time.Minute)
	if err := f.Tasks().RunSleepCheck(tasks.WithRunner(context.Background(), f.Tasks())); err != nil {
		t.Fatal(err)
	}
	if got := f.State(t, n); got != "asleep" {
		t.Fatalf("task %d is %s, want asleep", n, got)
	}
}

// eventually polls cond every 50 ms for up to 20 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRequests_Ask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, tc := range []struct {
		kind    string
		options []string
		want    []string
	}{
		{"question", nil, []string{}},
		{"choice", []string{"a", "b"}, []string{"a", "b"}},
		{"confirm", nil, []string{"yes", "no"}},
	} {
		body := map[string]any{"kind": tc.kind, "question": "Ship " + tc.kind + "?"}
		if tc.options != nil {
			body["options"] = tc.options
		}
		v := f.asked(t, body)
		if v.ID == "" || v.TaskNumber != f.n || v.Kind != tc.kind || v.Question != body["question"] ||
			!slices.Equal(v.Options, tc.want) || v.Options == nil || v.To.ID != f.A.ID || v.To.Username != "ada" ||
			v.State != "open" || v.CreatedAt != f.clock.Now().UTC().Format(audit.TimeLayout) {
			t.Fatalf("a %s request answered %+v", tc.kind, v)
		}
		if !slices.Contains(f.notices(t, f.n), "asked ada: "+v.Question) {
			t.Fatalf("no notice %q: %v", "asked ada: "+v.Question, f.notices(t, f.n))
		}

		// The same through MCP, with the session token.
		args := map[string]any{"number": f.n, "kind": tc.kind, "question": v.Question}
		if tc.options != nil {
			args["options"] = tc.options
		}
		text, isErr := f.mcpCall(t, f.tok, "request_human", args)
		var m requestView
		if isErr || json.Unmarshal([]byte(text), &m) != nil || m.Kind != tc.kind || !slices.Equal(m.Options, tc.want) ||
			m.To.ID != f.A.ID || m.State != "open" || m.ID == v.ID {
			t.Fatalf("request_human %s answered %s (error %v)", tc.kind, text, isErr)
		}
	}

	// The owner's PAT with tasks:drive.
	pat := f.CreatePAT(t, f.A.Key, "tasks:drive", "tasks:read")
	if r := f.ask(t, pat, f.n, map[string]any{"kind": "question", "question": "By PAT?"}); r.Status != http.StatusCreated {
		t.Fatalf("a request with the owner's PAT: status %d: %s", r.Status, r.Body)
	}

	// The agent's turn goes on: request_human answers at once, while the
	// turn that made the call still runs.
	m := f.CreateTask(t, f.A.Key, "sleep 3")
	f.WaitState(t, m, "working")
	start := time.Now()
	text, isErr := f.mcpCall(t, f.token(t, m), "request_human", map[string]any{"number": m, "kind": "confirm", "question": "Go on?"})
	if isErr || time.Since(start) > 2*time.Second || f.State(t, m) != "working" {
		t.Fatalf("request_human during a turn answered %s (error %v) after %v, the task %s", text, isErr, time.Since(start), f.State(t, m))
	}
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE task_number = ? AND state = 'open'`, m); got != 1 {
		t.Fatalf("task %d has %d open requests, want 1", m, got)
	}
}

func TestRequests_Rejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	opts := func(n int) []string {
		out := []string{}
		for i := range n {
			out = append(out, fmt.Sprintf("o%d", i))
		}
		return out
	}
	long := strings.Repeat("q", 2001)
	for _, tc := range []struct {
		name   string
		body   map[string]any
		status int
		msg    string
	}{
		{"unknown kind", map[string]any{"kind": "poll", "question": "q"}, 400, "kind must be question, choice or confirm"},
		{"empty question", map[string]any{"kind": "question", "question": ""}, 400, "question must be 1 to 2000 characters"},
		{"long question", map[string]any{"kind": "question", "question": long}, 400, "question must be 1 to 2000 characters"},
		{"2000 characters", map[string]any{"kind": "question", "question": long[:2000]}, 201, ""},
		{"one option", map[string]any{"kind": "choice", "question": "q", "options": opts(1)}, 400, "choice needs 2 to 10 options"},
		{"eleven options", map[string]any{"kind": "choice", "question": "q", "options": opts(11)}, 400, "choice needs 2 to 10 options"},
		{"two options", map[string]any{"kind": "choice", "question": "q", "options": opts(2)}, 201, ""},
		{"ten options", map[string]any{"kind": "choice", "question": "q", "options": opts(10)}, 201, ""},
		{"repeated option", map[string]any{"kind": "choice", "question": "q", "options": []string{"a", "a"}}, 400, "options must be distinct"},
		{"options on a question", map[string]any{"kind": "question", "question": "q", "options": opts(2)}, 400, "options apply to choice"},
		{"options on a confirm", map[string]any{"kind": "confirm", "question": "q", "options": opts(2)}, 400, "options apply to choice"},
	} {
		asks := f.count(t, `SELECT COUNT(*) FROM outpost_asks`)
		events := len(f.notices(t, f.n))
		r := f.ask(t, f.tok, f.n, tc.body)
		if r.Status != tc.status || (tc.msg != "" && r.ErrorMessage() != tc.msg) {
			t.Fatalf("%s: status %d %q, want %d %q", tc.name, r.Status, r.ErrorMessage(), tc.status, tc.msg)
		}
		grew := 0
		if tc.status == http.StatusCreated {
			grew = 1
		}
		if got := f.count(t, `SELECT COUNT(*) FROM outpost_asks`); got != asks+grew {
			t.Fatalf("%s: %d asks stored, want %d", tc.name, got, asks+grew)
		}
		if got := len(f.notices(t, f.n)); got != events+grew {
			t.Fatalf("%s: %d notices, want %d", tc.name, got, events+grew)
		}
	}

	if r := f.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", f.n), f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	asks := f.count(t, `SELECT COUNT(*) FROM outpost_asks`)
	if r := f.ask(t, f.A.Key, f.n, map[string]any{"kind": "question", "question": "q"}); r.Status != http.StatusConflict || r.ErrorMessage() != "task is archived" {
		t.Fatalf("a request of an archived task: status %d %q", r.Status, r.ErrorMessage())
	}
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_asks`); got != asks {
		t.Fatalf("a refused request was stored")
	}
}

func TestRequests_Redirect(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cID, _ := f.MakeMember(t, "cyd")
	if r := f.Do(t, http.MethodDelete, "/api/v1/team/members/"+cID, f.Admin.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("removing cyd: status %d: %s", r.Status, r.Body)
	}
	for _, to := range []string{"bob", f.B.ID, "nobody", "cyd"} {
		v := f.asked(t, map[string]any{"kind": "question", "question": "To " + to + "?", "to": to})
		if v.To.ID != f.A.ID || v.To.Username != "ada" {
			t.Fatalf("a request to %s is addressed to %+v, want ada", to, v.To)
		}
		want := "request addressed to ada: " + to + " cannot answer for this task"
		if !slices.Contains(f.notices(t, f.n), want) {
			t.Fatalf("no notice %q: %v", want, f.notices(t, f.n))
		}
	}
	before := len(f.notices(t, f.n))
	v := f.asked(t, map[string]any{"kind": "question", "question": "To ada?", "to": "ada"})
	if v.To.ID != f.A.ID {
		t.Fatalf("a request to ada is addressed to %+v", v.To)
	}
	if got := f.notices(t, f.n)[before:]; !slices.Equal(got, []string{"asked ada: To ada?"}) {
		t.Fatalf("a request to the owner appended %v, want only the asked notice", got)
	}
}

func TestRequests_Answer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v := f.asked(t, map[string]any{"kind": "choice", "question": "Which?", "options": []string{"a", "b"}})
	f.putToSleep(t, f.n)

	r := f.answer(t, f.A.Key, v.ID, "b")
	if r.Status != http.StatusOK {
		t.Fatalf("answering: status %d: %s", r.Status, r.Body)
	}
	var got requestView
	r.JSON(t, &got)
	if got.State != "answered" || got.Answer != "b" || got.AnsweredBy == nil || got.AnsweredBy.ID != f.A.ID ||
		got.AnsweredBy.Username != "ada" || got.AnsweredAt == nil {
		t.Fatalf("the answered request is %+v", got)
	}
	want := `Answer to "Which?": b`
	eventually(t, "the answer delivered", func() bool {
		return slices.Contains(f.transcriptOf(t, f.n, "agent"), "echo: "+want) && f.State(t, f.n) == "idle"
	})
	if !slices.Contains(f.notices(t, f.n), "woken by an answer") {
		t.Fatalf("the task was not woken: %v", f.notices(t, f.n))
	}
	rec, err := agenttest.ReadRecord(f.home(f.n))
	if err != nil {
		t.Fatal(err)
	}
	last := rec.Runs[len(rec.Runs)-1]
	if !slices.Contains(last.Args, "--resume") || len(last.Messages) == 0 || last.Messages[0].Text != want {
		t.Fatalf("the woken agent ran with %v and received %+v", last.Args, last.Messages)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_transcript tr JOIN outpost_tasks tk ON tk.id = tr.task_id
		WHERE tk.number = ? AND tr.kind = 'user' AND tr.author = ? AND tr.data LIKE ?`, f.n, f.A.ID, "%Which?%"); n != 1 {
		t.Fatalf("%d user events of the answer by ada, want 1", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_audit WHERE action = 'request.answer' AND actor_id = ?`, f.A.ID); n != 1 {
		t.Fatalf("%d audit entries request.answer by ada, want 1", n)
	}

	// On an awake idle task the answer is the next turn at once. The wake
	// gave the session a new token.
	f.tok = f.token(t, f.n)
	w := f.asked(t, map[string]any{"kind": "confirm", "question": "Now?"})
	if r := f.answer(t, f.A.Key, w.ID, "yes"); r.Status != http.StatusOK {
		t.Fatalf("answering on an idle task: status %d: %s", r.Status, r.Body)
	}
	eventually(t, "the answer as a turn", func() bool {
		return slices.Contains(f.transcriptOf(t, f.n, "agent"), `echo: Answer to "Now?": yes`)
	})
}

func TestRequests_AnswerRejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	choice := f.asked(t, map[string]any{"kind": "choice", "question": "Which?", "options": []string{"a", "b"}})
	confirm := f.asked(t, map[string]any{"kind": "confirm", "question": "Sure?"})
	question := f.asked(t, map[string]any{"kind": "question", "question": "Why?"})
	answered := f.asked(t, map[string]any{"kind": "question", "question": "Done?"})
	if r := f.answer(t, f.A.Key, answered.ID, "yes"); r.Status != http.StatusOK {
		t.Fatalf("the first answer: status %d", r.Status)
	}

	stateOf := func(id string) string {
		var s string
		_ = f.DB().SqlDB.QueryRow(`SELECT state || '|' || COALESCE(answer, '') || '|' || COALESCE(answered_by, '') FROM outpost_asks WHERE id = ?`, id).Scan(&s)
		return s
	}
	for _, tc := range []struct {
		name       string
		credential string
		id, answer string
		status     int
		msg        string
	}{
		{"not the addressee", f.B.Key, choice.ID, "a", 403, "this request is addressed to ada"},
		{"answered twice", f.A.Key, answered.ID, "again", 409, "request already answered"},
		{"not an option", f.A.Key, choice.ID, "c", 400, "answer must be one of: a, b"},
		{"not yes or no", f.A.Key, confirm.ID, "maybe", 400, "answer must be yes or no"},
		{"empty answer", f.A.Key, question.ID, "", 400, "answer must be 1 to 10000 characters"},
		{"long answer", f.A.Key, question.ID, strings.Repeat("x", 10001), 400, "answer must be 1 to 10000 characters"},
		{"the session token", f.tok, choice.ID, "a", 403, "this token is limited to task 1"},
		{"the admin token", f.Server.AdminToken, choice.ID, "a", 403, "only a person can answer"},
		{"unknown id", f.A.Key, "00000000-0000-0000-0000-000000000000", "a", 404, "request not found"},
	} {
		before := stateOf(tc.id)
		audits := f.count(t, `SELECT COUNT(*) FROM outpost_audit`)
		users := len(f.transcriptOf(t, f.n, "user"))
		r := f.answer(t, tc.credential, tc.id, tc.answer)
		if r.Status != tc.status || r.ErrorMessage() != tc.msg {
			t.Fatalf("%s: status %d %q, want %d %q", tc.name, r.Status, r.ErrorMessage(), tc.status, tc.msg)
		}
		if stateOf(tc.id) != before || f.count(t, `SELECT COUNT(*) FROM outpost_audit`) != audits {
			t.Fatalf("%s changed the request or the audit log", tc.name)
		}
		time.Sleep(100 * time.Millisecond)
		if len(f.transcriptOf(t, f.n, "user")) != users {
			t.Fatalf("%s sent a message", tc.name)
		}
	}
	if r := f.answer(t, f.A.Key, question.ID, strings.Repeat("x", 10000)); r.Status != http.StatusOK {
		t.Fatalf("an answer of 10000 characters: status %d %q", r.Status, r.ErrorMessage())
	}

	if r := f.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", f.n), f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d", r.Status)
	}
	if r := f.answer(t, f.A.Key, choice.ID, "a"); r.Status != http.StatusConflict || r.ErrorMessage() != "request cancelled" {
		t.Fatalf("after the archive: status %d %q, want 409 request cancelled", r.Status, r.ErrorMessage())
	}
}

func TestRequests_CancelledOnArchive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	one := f.asked(t, map[string]any{"kind": "question", "question": "One?"})
	two := f.asked(t, map[string]any{"kind": "question", "question": "Two?"})
	done := f.asked(t, map[string]any{"kind": "question", "question": "Done?"})
	if r := f.answer(t, f.A.Key, done.ID, "yes"); r.Status != http.StatusOK {
		t.Fatalf("answering: status %d", r.Status)
	}
	if _, err := f.DB().SqlDB.Exec(`INSERT INTO outpost_asks (id, type, task_number, kind, text, body, options, to_id, state, source, created_at)
		VALUES ('d-1', 'decision', ?, 'plan', 'Plan', '', '["approve","revise","abandon"]', ?, 'open', 'test', '2026-01-01T00:00:00.000Z')`,
		f.n, f.A.ID); err != nil {
		t.Fatal(err)
	}
	var handled atomic.Int32
	prev := decisions.OnAnswer("plan", func(context.Context, decisions.Decision, decisions.Answer) error {
		handled.Add(1)
		return nil
	})
	t.Cleanup(func() { decisions.OnAnswer("plan", prev) })
	if r := f.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", f.n), f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d", r.Status)
	}
	if n := handled.Load(); n != 0 {
		t.Fatalf("the archive ran the decision's handler %d times", n)
	}
	for id, want := range map[string]string{one.ID: "cancelled", two.ID: "cancelled", "d-1": "cancelled", done.ID: "answered"} {
		var state string
		if err := f.DB().SqlDB.QueryRow(`SELECT state FROM outpost_asks WHERE id = ?`, id).Scan(&state); err != nil || state != want {
			t.Fatalf("ask %s is %q (%v), want %s", id, state, err, want)
		}
	}
	if r := f.answer(t, f.A.Key, one.ID, "late"); r.Status != http.StatusConflict || r.ErrorMessage() != "request cancelled" {
		t.Fatalf("answering a cancelled request: status %d %q", r.Status, r.ErrorMessage())
	}
	// A request whose task was archived after it was read is not stored.
	ctx := clock.With(context.Background(), f.clock.Now)
	err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error {
		_, err := asks.CreateRequest(ctx, tx, asks.RequestSpec{TaskNumber: f.n, Kind: "question", Question: "Late?", To: f.A.ID, Source: asks.SourceRequest})
		return err
	})
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusConflict || he.Message != "task is archived" {
		t.Fatalf("a request of the archived task answered %v", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE text = 'Late?'`); n != 0 {
		t.Fatalf("%d requests stored for the archived task", n)
	}
}
