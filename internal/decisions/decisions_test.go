package decisions_test

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// syncBuffer is a log buffer safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fixture is a server with members ada (A, the owner of task 1) and bob
// (B), its clock, its log, and task 1's session token.
type fixture struct {
	*servertest.Sessions
	clock *servertest.Clock
	log   *syncBuffer
	tok   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clk := servertest.NewClock()
	log := &syncBuffer{}
	s := servertest.NewSessions(t, servertest.WithClock(clk), servertest.WithLogger(slog.New(slog.NewTextHandler(log, nil))),
		servertest.WithOptions(func(o *server.Options) {
			o.NotifyTick = 50 * time.Millisecond
			o.SleepCheckEvery, o.CheckinTick, o.CIPollEvery = time.Hour, time.Hour, time.Hour
		}))
	f := &fixture{Sessions: s, clock: clk, log: log}
	s.CreateTask(t, s.A.Key, "hello")
	s.WaitState(t, 1, "idle")
	home := filepath.Join(s.Local.VolumeDir("outpost-task-1"), "home", ".outpost", "token")
	deadline := time.Now().Add(20 * time.Second)
	for f.tok == "" && time.Now().Before(deadline) {
		b, _ := os.ReadFile(home)
		f.tok = strings.TrimSpace(string(b))
		time.Sleep(50 * time.Millisecond)
	}
	if f.tok == "" {
		t.Fatal("no session token")
	}
	return f
}

// create runs decisions.Create in a transaction with the server's clock;
// the transaction commits only when Create succeeds.
// tb is what the helpers need of a test, met by *testing.T and *rapid.T.
type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func (f *fixture) create(t tb, n decisions.New) (decisions.Decision, error) {
	t.Helper()
	ctx := clock.With(context.Background(), f.clock.Now)
	tx, err := f.DB().SqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	d, err := decisions.Create(ctx, tx, n)
	if err != nil {
		_ = tx.Rollback()
		return d, err
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return d, nil
}

// created fails the test unless the decision is created.
func (f *fixture) created(t tb, n decisions.New) decisions.Decision {
	t.Helper()
	d, err := f.create(t, n)
	if err != nil {
		t.Fatalf("creating %+v: %v", n, err)
	}
	return d
}

// answer answers the decision with the credential.
func (f *fixture) answer(t testing.TB, credential, id string, body map[string]any) *servertest.Response {
	t.Helper()
	return f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", credential, body)
}

func (f *fixture) count(t tb, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.DB().SqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// rowOf is the decision's stored answer, for comparing before and after.
func (f *fixture) rowOf(t tb, id string) string {
	t.Helper()
	var s string
	if err := f.DB().SqlDB.QueryRow(`SELECT state || '|' || COALESCE(answer, '') || '|' || COALESCE(comment, '') || '|' ||
		COALESCE(answered_by, '') || '|' || COALESCE(answered_at, '') FROM outpost_asks WHERE id = ?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// recorder records a kind's handler calls, and restores the kind's
// previous handler when the test ends.
type recorder struct {
	mu    sync.Mutex
	calls []call
	fail  error
}

type call struct {
	d decisions.Decision
	a decisions.Answer
	// committed is the decision's stored state when the handler ran.
	committed string
}

func (f *fixture) handle(t *testing.T, kind string) *recorder {
	t.Helper()
	rec := &recorder{}
	prev := decisions.OnAnswer(kind, func(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
		var state string
		_ = f.DB().SqlDB.QueryRow(`SELECT state FROM outpost_asks WHERE id = ?`, d.ID).Scan(&state)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.calls = append(rec.calls, call{d: d, a: a, committed: state})
		return rec.fail
	})
	t.Cleanup(func() { decisions.OnAnswer(kind, prev) })
	return rec
}

func (r *recorder) of(id string) []call {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []call
	for _, c := range r.calls {
		if c.d.ID == id {
			out = append(out, c)
		}
	}
	return out
}

// kinds are the kinds and their options.
var kinds = map[string][]string{
	"plan":                {"approve", "revise", "abandon"},
	"blocked":             {"revise", "abandon", "take_over"},
	"review_disagreement": {"side_with_reviewer", "side_with_implementer", "abandon", "take_over"},
	"approval":            {"approve", "reject", "abandon"},
	"conflict":            {"retry", "abandon", "take_over"},
	"policy":              {"adopt", "recheck"},
	"main_red":            {"resume"},
	"origin":              {"retry"},
	"session_failed":      {"retry", "abandon", "take_over"},
	"session_limit":       {"retry", "abandon", "take_over"},
}

func TestCreate_OptionsOfEachKind(t *testing.T) {
	f := newFixture(t)
	for kind, options := range kinds {
		n := decisions.New{Kind: kind, TaskNumber: 1, Title: "Decide " + kind, Body: "why " + kind}
		to, name := f.A, "ada"
		if kind == "approval" {
			n.To, to, name = f.B.ID, f.B, "bob"
		}
		d := f.created(t, n)
		if d.ID == "" || d.Kind != kind || d.TaskNumber != 1 || d.ItemRef != "" || d.Title != n.Title || d.Body != n.Body ||
			!slices.Equal(d.Options, options) || d.To.ID != to.ID || d.To.Username != name ||
			d.State != "open" || d.CreatedAt != f.clock.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00") {
			t.Fatalf("a %s decision is %+v", kind, d)
		}
		r := f.Do(t, http.MethodGet, "/api/v1/decisions/"+d.ID, to.Key, nil)
		var got map[string]any
		r.JSON(t, &got)
		if r.Status != http.StatusOK || got["id"] != d.ID || got["kind"] != kind || got["title"] != n.Title ||
			got["body"] != n.Body || got["state"] != "open" || got["task_number"] != float64(1) ||
			fmt.Sprint(got["options"]) != fmt.Sprint(options) ||
			fmt.Sprint(got["to"]) != fmt.Sprint(map[string]any{"id": to.ID, "username": name}) {
			t.Fatalf("GET a %s decision: status %d %v", kind, r.Status, got)
		}
	}
	// An item's decision, addressed to the member given.
	d := f.created(t, decisions.New{Kind: "blocked", ItemRef: "it-1", Title: "Blocked", To: f.B.ID})
	if d.TaskNumber != 0 || d.ItemRef != "it-1" || d.To.ID != f.B.ID {
		t.Fatalf("an item decision is %+v", d)
	}
}

// ruleOf is the message of the first rule the decision breaks, "" for
// none: the reference list of the rules.
func ruleOf(kind string, task int64, item, to string, titleLen int, member func(string) bool) string {
	if _, ok := kinds[kind]; !ok {
		return "unknown decision kind " + kind
	}
	switch {
	case task == 0 && item == "":
		return "a decision needs a task or an item"
	case task != 0 && item != "":
		return "give either a task or an item"
	case task != 0 && task != 1:
		return fmt.Sprintf("task %d not found", task)
	case to != "" && kind != "approval" && item == "":
		return "to applies to approval"
	case kind == "approval" && to == "":
		return "approval needs the member who approves"
	case kind == "approval" && !member(to):
		return "approver is not a member"
	case item != "" && to == "":
		return "an item decision needs its addressee"
	case item != "" && !member(to):
		return "addressee is not a member"
	case titleLen < 1 || titleLen > 200:
		return "title must be 1 to 200 characters"
	}
	return ""
}

func TestCreate_Rules(t *testing.T) {
	f := newFixture(t)
	stranger := "00000000-0000-0000-0000-00000000dead"
	member := func(id string) bool { return id == f.A.ID || id == f.B.ID }
	kindsAndVote := append(slices.Sorted(func(yield func(string) bool) {
		for k := range kinds {
			if !yield(k) {
				return
			}
		}
	}), "vote")
	check := func(t tb, kind string, task int64, item, to string, titleLen int) {
		before := f.count(t, `SELECT COUNT(*) FROM outpost_asks`)
		n := decisions.New{Kind: kind, TaskNumber: task, ItemRef: item, To: to, Title: strings.Repeat("t", titleLen)}
		_, err := f.create(t, n)
		want := ruleOf(kind, task, item, to, titleLen, member)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Fatalf("Create(%+v): error %q, want %q", n, got, want)
		}
		grew := 0
		if want == "" {
			grew = 1
		}
		if after := f.count(t, `SELECT COUNT(*) FROM outpost_asks`); after != before+grew {
			t.Fatalf("Create(%+v): %d decisions stored, want %d", n, after-before, grew)
		}
	}
	for _, row := range []struct {
		kind       string
		task       int64
		item, to   string
		titleLen   int
		wantErrMsg string
	}{
		{"vote", 1, "", "", 5, "unknown decision kind vote"},
		{"approval", 1, "", "", 5, "approval needs the member who approves"},
		{"approval", 1, "", stranger, 5, "approver is not a member"},
		{"plan", 1, "", f.B.ID, 5, "to applies to approval"},
		{"plan", 0, "", "", 5, "a decision needs a task or an item"},
		{"plan", 9, "", "", 5, "task 9 not found"},
		{"plan", 1, "", "", 200, ""},
		{"plan", 1, "", "", 201, "title must be 1 to 200 characters"},
		{"plan", 1, "it-1", "", 5, "give either a task or an item"},
		{"plan", 0, "it-1", "", 5, "an item decision needs its addressee"},
		{"plan", 0, "it-1", stranger, 5, "addressee is not a member"},
	} {
		if got := ruleOf(row.kind, row.task, row.item, row.to, row.titleLen, member); got != row.wantErrMsg {
			t.Fatalf("the reference list says %q for %+v, want %q", got, row, row.wantErrMsg)
		}
		check(t, row.kind, row.task, row.item, row.to, row.titleLen)
	}
	rapid.Check(t, func(rt *rapid.T) {
		kind := rapid.SampledFrom(kindsAndVote).Draw(rt, "kind")
		task := rapid.SampledFrom([]int64{0, 1, 9}).Draw(rt, "task")
		item := rapid.SampledFrom([]string{"", "it-1"}).Draw(rt, "item")
		to := rapid.SampledFrom([]string{"", f.B.ID, stranger}).Draw(rt, "to")
		titleLen := rapid.SampledFrom([]int{0, 1, 200, 201}).Draw(rt, "title")
		check(rt, kind, task, item, to, titleLen)
	})
}

func TestAnswer_CallsHandlerOnce(t *testing.T) {
	f := newFixture(t)
	rec := f.handle(t, "plan")
	d := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "The plan"})
	r := f.answer(t, f.A.Key, d.ID, map[string]any{"option": "revise", "comment": "smaller"})
	var got map[string]any
	r.JSON(t, &got)
	if r.Status != http.StatusOK || got["state"] != "answered" || got["option"] != "revise" || got["comment"] != "smaller" ||
		fmt.Sprint(got["answered_by"]) != fmt.Sprint(map[string]any{"id": f.A.ID, "username": "ada"}) || got["answered_at"] == nil {
		t.Fatalf("answering: status %d %v", r.Status, got)
	}
	calls := rec.of(d.ID)
	if len(calls) != 1 || calls[0].a.Option != "revise" || calls[0].a.Comment != "smaller" || calls[0].a.By != f.A.ID ||
		calls[0].a.At.IsZero() || calls[0].committed != "answered" || calls[0].d.Kind != "plan" {
		t.Fatalf("the handler ran %+v", calls)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_audit WHERE action = 'decision.answer' AND actor_id = ? AND subject_id = ?
		AND details LIKE '%"kind":"plan"%' AND details LIKE '%"option":"revise"%'`, f.A.ID, d.ID); n != 1 {
		t.Fatalf("%d audit entries decision.answer, want 1", n)
	}

	// A's PAT with decisions:answer.
	pat := f.CreatePAT(t, f.A.Key, "decisions:answer")
	d2 := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Again"})
	if r := f.answer(t, pat, d2.ID, map[string]any{"option": "approve"}); r.Status != http.StatusOK {
		t.Fatalf("answering with a PAT: status %d %q", r.Status, r.ErrorMessage())
	}
	// A kind with no handler.
	decisions.OnAnswer("origin", nil)
	d3 := f.created(t, decisions.New{Kind: "origin", TaskNumber: 1, Title: "Origin"})
	if r := f.answer(t, f.A.Key, d3.ID, map[string]any{"option": "retry"}); r.Status != http.StatusOK || !strings.HasPrefix(f.rowOf(t, d3.ID), "answered|retry|") {
		t.Fatalf("answering a kind with no handler: status %d %q", r.Status, r.ErrorMessage())
	}
	// Comments of 2000 and 2001 characters.
	d4 := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Long"})
	if r := f.answer(t, f.A.Key, d4.ID, map[string]any{"option": "approve", "comment": strings.Repeat("c", 2001)}); r.Status != http.StatusBadRequest ||
		r.ErrorMessage() != "comment must be at most 2000 characters" {
		t.Fatalf("a comment of 2001: status %d %q", r.Status, r.ErrorMessage())
	}
	if r := f.answer(t, f.A.Key, d4.ID, map[string]any{"option": "approve", "comment": strings.Repeat("c", 2000)}); r.Status != http.StatusOK {
		t.Fatalf("a comment of 2000: status %d %q", r.Status, r.ErrorMessage())
	}
	// A failing handler: the answer stands.
	rec.fail = fmt.Errorf("the engine is down")
	d5 := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Failing"})
	if r := f.answer(t, f.A.Key, d5.ID, map[string]any{"option": "abandon"}); r.Status != http.StatusOK {
		t.Fatalf("a failing handler: status %d %q", r.Status, r.ErrorMessage())
	}
	if !strings.HasPrefix(f.rowOf(t, d5.ID), "answered|abandon|") || len(rec.of(d5.ID)) != 1 {
		t.Fatalf("after a failing handler the decision is %s, the handler ran %d times", f.rowOf(t, d5.ID), len(rec.of(d5.ID)))
	}
	if want := "decision " + d5.ID + ": handler failed: the engine is down"; !strings.Contains(f.log.String(), want) {
		t.Fatalf("the log lacks %q:\n%s", want, f.log.String())
	}
}

func TestAnswer_Rejects(t *testing.T) {
	f := newFixture(t)
	rec := f.handle(t, "plan")
	d := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "The plan"})
	unlimited := f.CreatePAT(t, f.A.Key, "tasks:read", "tasks:drive")
	for _, tc := range []struct {
		name       string
		credential string
		id         string
		body       map[string]any
		status     int
		msg        string
	}{
		{"the session token", f.tok, d.ID, map[string]any{"option": "revise"}, 403, "this token is limited to task 1"},
		{"a PAT without decisions:answer", unlimited, d.ID, map[string]any{"option": "revise"}, 403, "insufficient permissions"},
		{"the admin token", f.Server.AdminToken, d.ID, map[string]any{"option": "revise"}, 403, "only a person can answer"},
		{"not the addressee", f.B.Key, d.ID, map[string]any{"option": "revise"}, 403, "this decision is addressed to ada"},
		{"not an option", f.A.Key, d.ID, map[string]any{"option": "maybe"}, 400, "option must be one of: approve, revise, abandon"},
		{"a long comment", f.A.Key, d.ID, map[string]any{"option": "revise", "comment": strings.Repeat("c", 2001)}, 400, "comment must be at most 2000 characters"},
		{"a comment of 2000", f.A.Key, d.ID, map[string]any{"option": "revise", "comment": strings.Repeat("c", 2000)}, 200, ""},
		{"answered twice", f.A.Key, d.ID, map[string]any{"option": "approve"}, 409, "decision already answered: revise by ada"},
		{"unknown id", f.A.Key, "00000000-0000-0000-0000-000000000000", map[string]any{"option": "revise"}, 404, "decision not found"},
	} {
		before := f.rowOf(t, d.ID)
		audits := f.count(t, `SELECT COUNT(*) FROM outpost_audit`)
		calls := len(rec.of(d.ID))
		r := f.answer(t, tc.credential, tc.id, tc.body)
		if r.Status != tc.status || (tc.msg != "" && r.ErrorMessage() != tc.msg) {
			t.Fatalf("%s: status %d %q, want %d %q", tc.name, r.Status, r.ErrorMessage(), tc.status, tc.msg)
		}
		if tc.status == http.StatusOK {
			if len(rec.of(d.ID)) != calls+1 {
				t.Fatalf("%s: the handler did not run", tc.name)
			}
			continue
		}
		if f.rowOf(t, d.ID) != before || f.count(t, `SELECT COUNT(*) FROM outpost_audit`) != audits || len(rec.of(d.ID)) != calls {
			t.Fatalf("%s changed the decision, the audit log or ran the handler", tc.name)
		}
	}

	// A decision of a task archived after it was created.
	c := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Cancelled"})
	if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/archive", f.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d", r.Status)
	}
	if r := f.answer(t, f.A.Key, c.ID, map[string]any{"option": "approve"}); r.Status != http.StatusConflict || r.ErrorMessage() != "decision cancelled" {
		t.Fatalf("a cancelled decision: status %d %q", r.Status, r.ErrorMessage())
	}
	if len(rec.of(c.ID)) != 0 {
		t.Fatal("the handler ran for a cancelled decision")
	}
}

func TestAnswer_ExactlyOnce(t *testing.T) {
	f := newFixture(t)
	rec := f.handle(t, "conflict")
	options := kinds["conflict"]
	rapid.Check(t, func(rt *rapid.T) {
		d := f.created(rt, decisions.New{Kind: "conflict", TaskNumber: 1, Title: "Race"})
		answers := rapid.SliceOfN(rapid.SampledFrom(options), 2, 8).Draw(rt, "answers")
		workers := rapid.IntRange(1, 4).Draw(rt, "workers")
		type result struct {
			status int
			msg    string
			option string
		}
		results := make([]result, len(answers))
		var wg sync.WaitGroup
		next := make(chan int, len(answers))
		for i := range answers {
			next <- i
		}
		close(next)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					r := f.answer(t, f.A.Key, d.ID, map[string]any{"option": answers[i]})
					results[i] = result{r.Status, r.ErrorMessage(), answers[i]}
				}
			}()
		}
		wg.Wait()
		var won []result
		for _, r := range results {
			switch {
			case r.status == http.StatusOK:
				won = append(won, r)
			case r.status != http.StatusConflict || !strings.HasPrefix(r.msg, "decision already answered: "):
				rt.Fatalf("an answer got %d %q", r.status, r.msg)
			}
		}
		if len(won) != 1 {
			rt.Fatalf("%d answers were accepted, want 1: %+v", len(won), results)
		}
		if !strings.HasPrefix(f.rowOf(rt, d.ID), "answered|"+won[0].option+"|") {
			rt.Fatalf("stored %s, the accepted answer was %s", f.rowOf(rt, d.ID), won[0].option)
		}
		if calls := rec.of(d.ID); len(calls) != 1 || calls[0].a.Option != won[0].option {
			rt.Fatalf("the handler ran %+v", calls)
		}
	})
}

func TestDecision_NoTimeout(t *testing.T) {
	f := newFixture(t)
	rec := f.handle(t, "main_red")
	d := f.created(t, decisions.New{Kind: "main_red", TaskNumber: 1, Title: "Main is red"})
	f.clock.Advance(365 * 24 * time.Hour)
	ctx := tasks.WithRunner(clock.With(context.Background(), f.clock.Now), f.Tasks())
	for _, run := range []func(context.Context) error{f.Tasks().RunSleepCheck, f.Tasks().RunCheckins, f.Tasks().RunCIPoll} {
		if err := run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond) // four notification ticks
	if got := f.rowOf(t, d.ID); got != "open||||" || len(rec.of(d.ID)) != 0 {
		t.Fatalf("after a year the decision is %s and the handler ran %d times", got, len(rec.of(d.ID)))
	}

	// No wall-clock timer in the package can answer a decision.
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "time" &&
				slices.Contains([]string{"AfterFunc", "NewTimer", "After", "Tick", "NewTicker"}, sel.Sel.Name) {
				t.Errorf("%s: time.%s", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
}

func TestDecision_Show(t *testing.T) {
	f := newFixture(t)
	_, cKey := f.MakeMember(t, "cyd")
	d := f.created(t, decisions.New{Kind: "approval", TaskNumber: 1, Title: "Approve", To: f.B.ID})
	for _, tc := range []struct {
		who, key string
		status   int
	}{{"bob, the addressee", f.B.Key, 200}, {"ada, the owner", f.A.Key, 200}, {"cyd", cKey, 404}} {
		r := f.Do(t, http.MethodGet, "/api/v1/decisions/"+d.ID, tc.key, nil)
		if r.Status != tc.status || (tc.status == 404 && r.ErrorMessage() != "decision not found") {
			t.Fatalf("GET as %s: status %d %q", tc.who, r.Status, r.ErrorMessage())
		}
	}
	if r := f.Do(t, http.MethodGet, "/api/v1/decisions/nope", f.A.Key, nil); r.Status != 404 || r.ErrorMessage() != "decision not found" {
		t.Fatalf("GET an unknown decision: status %d %q", r.Status, r.ErrorMessage())
	}
}
