package rules_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// member is a member of the fixture's team: their id, username and API
// key.
type member struct {
	ID, Name, Key string
}

// oldADR is the ADR every workspace's default branch holds.
const oldADR = "docs/adr/0003-old.md"

// packageTitle is the title of item 1's package, which its plan
// decision's title names.
const packageTitle = "Greet the world"

// fixture is a test server on the local engine with the fake agent and
// no item loop: the Parley workspace p, the GitHub workspace g and the
// Git workspace q, each with a default branch holding docs/adr/0003-old.md;
// the members a (with a claude-code account) and b, and an Admin; a's
// task 1 on p, a's item 1 on p in planning with an open plan decision d,
// a's task 3 on q with an open request r to a, b a Driver of task 3, and
// a's task 4 on g with an open request r4 to a.
type fixture struct {
	s     *servertest.Server
	clock *servertest.Clock

	admin, a, b member

	p      *fakeparley.Hub
	g      *fakegithub.Hub
	q      *gitrepo.Repo
	qURL   string
	gRepo  *gitrepo.Repo
	pRepo  *gitrepo.Repo
	task1  int64
	task3  int64
	task4  int64
	item1  int64
	d      string
	r, r4  string
	stamps int
}

// newFixture starts the server with the options and builds the fixture.
func newFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	local := enginetest.New()
	t.Cleanup(func() { _ = local.Close() })
	local.PathDirs(agenttest.Install(t))
	f := &fixture{clock: servertest.NewClock()}
	noLoop := servertest.WithOptions(func(o *server.Options) { o.ItemTick, o.IssueTick = -1, -1 })
	f.s = servertest.New(t, append([]servertest.Option{servertest.WithEngine(local), servertest.WithClock(f.clock), noLoop}, opts...)...)
	f.s.Tasks().SetSessionURL(func() string { return f.s.URL })
	f.admin.ID, f.admin.Key = f.s.AdminKey(t)
	f.admin.Name = "admin"
	f.a.Name, f.b.Name = "a", "b"
	f.a.ID, f.a.Key = f.s.MakeMember(t, "a")
	f.b.ID, f.b.Key = f.s.MakeMember(t, "b")
	f.s.ConnectAccount(t, f.a.Key, "claude-code", "api_key", "a-key")
	f.s.ConnectAccount(t, f.b.Key, "claude-code", "api_key", "b-key")
	old := map[string]string{oldADR: "# 0003. Old\n"}

	f.p = fakeparley.New(t)
	f.pRepo = f.p.AddWorkspace(t, "p")
	f.pRepo.Commit(t, gitrepo.DefaultBranch, old, "add an ADR")
	f.p.SetPolicy("p", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{
		Checks: []string{"outpost-gate", "outpost-review", "outpost-release"}, FreshChecks: true,
	}})
	f.register(t, map[string]any{"name": "p", "hub": "parley", "repo": "p", "hub_url": f.p.URL(), "credential": f.p.Token()})

	f.g = fakegithub.New(t)
	f.gRepo = f.g.AddRepo(t, "acme/g")
	f.gRepo.Commit(t, gitrepo.DefaultBranch, old, "add an ADR")
	f.g.SetProtection("acme/g", "main", &fakegithub.Protection{Contexts: []string{"outpost-gate", "outpost-review", "outpost-release"}})
	f.register(t, map[string]any{"name": "g", "hub": "github", "repo": "acme/g", "hub_url": f.g.URL(), "credential": f.g.Token()})

	f.q = gitrepo.New(t)
	f.q.Commit(t, gitrepo.DefaultBranch, old, "add an ADR")
	f.qURL = gitrepo.ServeHTTP(t, "127.0.0.1:0", f.q).RepoURL()
	f.register(t, map[string]any{"name": "q", "hub": "git", "repo": f.qURL})

	f.task1 = f.createTask(t, f.a, "p")
	f.createTask(t, f.a, "q")
	f.task3 = f.createTask(t, f.a, "q")
	f.task4 = f.createTask(t, f.a, "g")
	if r := f.s.Do(t, http.MethodPut, path("tasks", f.task3, "grants", "b"), f.a.Key, map[string]any{"role": "driver"}); r.Status != http.StatusOK {
		t.Fatalf("granting b driver: %d %s", r.Status, r.Body)
	}

	f.exec(t, `UPDATE outpost_workspaces SET spec_root = 1, items_allowed = 1, items_reason = '' WHERE name = 'p'`)
	f.item1 = f.createItem(t, f.a, "p", "Item one")
	f.exec(t, `UPDATE outpost_items SET state = 'planning', hold = '' WHERE number = ?`, f.item1)
	f.d = f.decision(t, decisions.New{Kind: "plan", ItemRef: strconv.FormatInt(f.item1, 10),
		Title: fmt.Sprintf("Plan for item %d: %s", f.item1, packageTitle), Body: "The plan of item one.", To: f.a.ID})
	f.r = f.request(t, f.task3, "Use tabs?")
	f.r4 = f.request(t, f.task4, "Keep the CLI flags short?")
	for _, n := range []int64{f.task1, f.task3, f.task4} {
		f.waitTask(t, n, "idle")
	}
	return f
}

// register registers the workspace with the fields and the defaults.
func (f *fixture) register(t *testing.T, fields map[string]any) {
	t.Helper()
	body := map[string]any{"default_branch": "main", "health_command": "test -f README.md",
		"image": "registry.test/outpost/" + fields["name"].(string) + ":1"}
	for k, v := range fields {
		body[k] = v
	}
	if r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, body); r.Status != http.StatusCreated {
		t.Fatalf("registering %s: %d %s", fields["name"], r.Status, r.Body)
	}
}

// createTask creates a claude-code task of the member on the workspace and
// answers its number.
func (f *fixture) createTask(t *testing.T, m member, ws string) int64 {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", m.Key, map[string]any{
		"workspace": ws, "prompt": "say hi", "agent": "claude-code", "model": "sonnet"})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task on %s: %d %s", ws, r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// createItem creates an unplanned change item of the member on the
// workspace and answers its number.
func (f *fixture) createItem(t *testing.T, m member, ws, title string) int64 {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/items", m.Key, map[string]any{
		"workspace": ws, "kind": "change", "title": title, "text": "Do " + title, "plan": false})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: %d %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// tx runs fn in a transaction of the server's database.
func (f *fixture) tx(t *testing.T, fn func(tx *sql.Tx) error) {
	t.Helper()
	tx, err := f.s.DB().SqlDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// decision stores the open decision and answers its id.
func (f *fixture) decision(t *testing.T, n decisions.New) string {
	t.Helper()
	var id string
	f.tx(t, func(tx *sql.Tx) error {
		d, err := decisions.Create(context.Background(), tx, n)
		id = d.ID
		return err
	})
	return id
}

// taskDecision stores an open plan decision of task n, which goes to its
// owner and has no handler, and answers its id.
func (f *fixture) taskDecision(t *testing.T, n int64, title, body string) string {
	t.Helper()
	return f.decision(t, decisions.New{Kind: "plan", TaskNumber: n, Title: title, Body: body})
}

// request stores an open confirm request of task n to a, as its agent
// asks, and answers its id.
func (f *fixture) request(t *testing.T, n int64, question string) string {
	t.Helper()
	var id string
	f.tx(t, func(tx *sql.Tx) error {
		a, err := asks.CreateRequest(context.Background(), tx, asks.RequestSpec{
			TaskNumber: n, Kind: "confirm", Question: question, To: f.a.ID})
		id = a.ID
		return err
	})
	return id
}

// exec runs the statement on the server's database.
func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.s.DB().SqlDB.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// count answers the query's count.
func (f *fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.s.DB().SqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// text answers the query's one text value.
func (f *fixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s string
	if err := f.s.DB().SqlDB.QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}

// state answers the ask's state.
func (f *fixture) state(t *testing.T, id string) string {
	t.Helper()
	return f.text(t, `SELECT state FROM outpost_asks WHERE id = ?`, id)
}

// ruleDecisions counts the open rule decisions to the member.
func (f *fixture) ruleDecisions(t *testing.T, m member) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE kind = 'rule' AND state = 'open' AND to_id = ?`, m.ID)
}

// taskNotices answers the texts of task n's notices.
func (f *fixture) taskNotices(t *testing.T, n int64) []string {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT e.data FROM outpost_transcript e JOIN outpost_tasks x ON x.id = e.task_id
		WHERE x.number = ? AND e.kind = 'notice' ORDER BY e.seq`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
		var v struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(data), &v)
		out = append(out, v.Text)
	}
	return out
}

// itemNotices answers the texts of item n's notices.
func (f *fixture) itemNotices(t *testing.T, n int64) []string {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT text FROM outpost_item_notices WHERE item_number = ? ORDER BY rowid`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// messages counts the messages queued or delivered to task n.
func (f *fixture) messages(t *testing.T, n int64) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_messages m JOIN outpost_tasks x ON x.id = m.task_id WHERE x.number = ?`, n)
}

// waitTask waits until task n is in the state.
func (f *fixture) waitTask(t *testing.T, n int64, state string) {
	t.Helper()
	eventually(t, fmt.Sprintf("task %d is %s", n, state), func() bool {
		return f.text(t, `SELECT state FROM outpost_tasks WHERE number = ?`, n) == state
	})
}

// eventually polls cond every 20 ms until it holds, failing the test with
// what after 30 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 30 s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// path is the API path of the parts.
func path(parts ...any) string {
	p := "/api/v1"
	for _, part := range parts {
		p += "/" + fmt.Sprint(part)
	}
	return p
}

// wantError fails the test unless the response has the status and the
// message.
func wantError(t *testing.T, r *servertest.Response, status int, message string) {
	t.Helper()
	if r.Status != status || r.ErrorMessage() != message {
		t.Fatalf("got %d %q, want %d %q: %s", r.Status, r.ErrorMessage(), status, message, r.Body)
	}
}

// today is the test clock's date in UTC.
func (f *fixture) today() string { return f.clock.Now().UTC().Format("2006-01-02") }

// git runs git in the bare repository and answers its output, failing
// the test on an error.
func git(t *testing.T, repo *gitrepo.Repo, args ...string) string {
	t.Helper()
	out, err := gitErr(repo, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// gitErr runs git in the bare repository and answers its output.
func gitErr(repo *gitrepo.Repo, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repo.Dir}, args...)...)
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\n"), err
}

// show answers the file at the ref of the bare repository.
func show(t *testing.T, repo *gitrepo.Repo, ref, file string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo.Dir, "show", ref+":"+file)
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git show %s:%s: %v", ref, file, err)
	}
	return string(out)
}

// ruleView is a rule as an answer and GET /rules/:id give it.
type ruleView struct {
	ID     int64  `json:"id"`
	Form   string `json:"form"`
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Change *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"change"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	Commit string `json:"commit"`
	Text   string `json:"text"`
}

// answered is an answer's view with its rule.
type answered struct {
	State string          `json:"state"`
	Rule  json.RawMessage `json:"rule"`
}

// rule decodes the answer's rule, nil for null or absent.
func (a answered) rule(t *testing.T) *ruleView {
	t.Helper()
	if len(a.Rule) == 0 || string(a.Rule) == "null" {
		return nil
	}
	var v ruleView
	if err := json.Unmarshal(a.Rule, &v); err != nil {
		t.Fatal(err)
	}
	return &v
}

// decide answers decision id as m with the body, wanting 200.
func (f *fixture) decide(t *testing.T, m member, id string, body map[string]any) answered {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, path("decisions", id, "answer"), m.Key, body)
	if r.Status != http.StatusOK {
		t.Fatalf("answering decision %s: %d %s", id, r.Status, r.Body)
	}
	var v answered
	r.JSON(t, &v)
	return v
}

// answer answers request id as m with the body, wanting 200.
func (f *fixture) answer(t *testing.T, m member, id string, body map[string]any) answered {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, path("requests", id, "answer"), m.Key, body)
	if r.Status != http.StatusOK {
		t.Fatalf("answering request %s: %d %s", id, r.Status, r.Body)
	}
	var v answered
	r.JSON(t, &v)
	return v
}

// openRule answers the open rule decision of rule id: its id, title and
// body.
func (f *fixture) openRule(t *testing.T, id int64) (string, string, string) {
	t.Helper()
	var did, title, body string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT a.id, a.text, a.body FROM outpost_asks a JOIN outpost_rules r ON r.decision_id = a.id
		WHERE r.id = ? AND a.state = 'open'`, id).Scan(&did, &title, &body); err != nil {
		t.Fatalf("the open rule decision of rule %d: %v", id, err)
	}
	return did, title, body
}
