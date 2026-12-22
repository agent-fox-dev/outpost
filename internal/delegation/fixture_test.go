package delegation_test

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// member is a member of the fixture's team: their id, API key and, when
// they have one, their claude-code account's id.
type member struct {
	ID, Name, Key, Account string
}

// fixture is a test server on the local engine with the fake agent: the
// git workspaces w and s over one repository, s with a spec root, the git
// workspace v of another repository and the Parley workspace pw; the
// members a and b with claude-code accounts, c without, and an Admin; a's
// task 1 on w in mode auto, a's task 2 on s in mode full and a's item 1
// on s, not planned.
type fixture struct {
	s     *servertest.Server
	eng   *enginetest.Local
	clock *servertest.Clock

	admin, a, b, c member

	repo, other *gitrepo.Repo
	p           *fakeparley.Hub

	task1, task2, item1 int64
}

// newFixture starts the server with the options and builds the fixture.
func newFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	local := enginetest.New()
	t.Cleanup(func() { _ = local.Close() })
	local.PathDirs(agenttest.Install(t))
	f := &fixture{eng: local, clock: servertest.NewClock()}
	f.s = servertest.New(t, append([]servertest.Option{servertest.WithEngine(local), servertest.WithClock(f.clock)}, opts...)...)
	// The sessions, run on the host, reach the server at its own address.
	f.s.Tasks().SetSessionURL(func() string { return f.s.URL })
	f.admin.ID, f.admin.Key = f.s.AdminKey(t)
	f.admin.Name = "admin"
	for _, m := range []*member{&f.a, &f.b, &f.c} {
		m.Name = map[*member]string{&f.a: "a", &f.b: "b", &f.c: "c"}[m]
		m.ID, m.Key = f.s.MakeMember(t, m.Name)
	}
	f.a.Account = f.s.ConnectAccount(t, f.a.Key, "claude-code", "api_key", "a-key").ID
	f.b.Account = f.s.ConnectAccount(t, f.b.Key, "claude-code", "api_key", "b-key").ID

	f.repo = gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", f.repo)
	f.register(t, "w", srv.RepoURL())
	f.register(t, "s", srv.RepoURL())
	f.exec(t, `UPDATE outpost_workspaces SET spec_root = 1, items_allowed = 1, items_reason = '' WHERE name = 's'`)
	f.other = gitrepo.New(t)
	f.register(t, "v", gitrepo.ServeHTTP(t, "127.0.0.1:0", f.other).RepoURL())
	f.p = fakeparley.New(t)
	f.p.AddWorkspace(t, "pw")
	f.p.SetPolicy("pw", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{
		Checks: []string{"outpost-gate", "outpost-review", "outpost-release"}, FreshChecks: true,
	}})
	if r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": "pw", "hub": "parley", "repo": "pw", "hub_url": f.p.URL(), "credential": f.p.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": "registry.test/outpost/pw:1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering pw: %d %s", r.Status, r.Body)
	}

	f.task1 = f.createTask(t, f.a, map[string]any{"workspace": "w", "prompt": "say 1", "mode": "auto"})
	f.task2 = f.createTask(t, f.a, map[string]any{"workspace": "s", "prompt": "say 2", "mode": "full"})
	f.item1 = f.createItem(t, f.a, map[string]any{"workspace": "s", "kind": "change", "title": "Item one", "text": "Do one", "plan": false})
	f.waitTask(t, f.task1, "idle")
	f.waitTask(t, f.task2, "idle")
	return f
}

// register registers the git workspace name over the repository URL.
func (f *fixture) register(t *testing.T, name, url string) {
	t.Helper()
	if r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": name, "hub": "git", "repo": url, "default_branch": "main",
		"health_command": "test -f README.md", "image": "registry.test/outpost/" + name + ":1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering %s: %d %s", name, r.Status, r.Body)
	}
}

// createTask creates a claude-code task of the member with the body's
// fields, failing the test on anything but 201, and answers its number.
func (f *fixture) createTask(t *testing.T, m member, fields map[string]any) int64 {
	t.Helper()
	body := map[string]any{"agent": "claude-code", "model": "sonnet"}
	for k, v := range fields {
		body[k] = v
	}
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", m.Key, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: %d %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// createItem creates an item of the member with the body, failing the
// test on anything but 201, and answers its number.
func (f *fixture) createItem(t *testing.T, m member, body map[string]any) int64 {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/items", m.Key, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: %d %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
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

// waitTask waits until task n is in the state.
func (f *fixture) waitTask(t *testing.T, n int64, state string) {
	t.Helper()
	eventually(t, fmt.Sprintf("task %d is %s", n, state), func() bool {
		return f.text(t, `SELECT state FROM outpost_tasks WHERE number = ?`, n) == state
	})
}

// eventually polls cond every 20 ms until it holds, failing the test with
// what after 20 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s: %s", what)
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

// execsOf is every exec in a container of task n, in order.
func (f *fixture) execsOf(n int64) []enginetest.ExecRecord {
	ids := map[string]bool{}
	for _, c := range f.eng.Containers() {
		if c.Name == "outpost-task-"+strconv.FormatInt(n, 10) {
			ids[c.ID] = true
		}
	}
	var out []enginetest.ExecRecord
	for _, e := range f.eng.Execs() {
		if ids[e.ContainerID] {
			out = append(out, e)
		}
	}
	return out
}

// agentExecs is every exec of task n that started its agent.
func (f *fixture) agentExecs(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		// codex runs behind sh -c, which reads the session token first.
		if len(e.Cmd) > 0 && (e.Cmd[0] == "claude" || e.Cmd[0] == "codex" ||
			len(e.Cmd) > 3 && e.Cmd[0] == "sh" && e.Cmd[3] == "codex") {
			out = append(out, e)
		}
	}
	return out
}

// gitConfigs are the values task n's execs set with git config for the
// key, in order.
func (f *fixture) gitConfigs(n int64, key string) []string {
	var out []string
	for _, e := range f.execsOf(n) {
		if i := slices.Index(e.Cmd, key); i > 0 && i+1 < len(e.Cmd) && slices.Contains(e.Cmd, "config") {
			out = append(out, e.Cmd[i+1])
		}
	}
	return out
}

// auditActions are the team audit log's actions among those given, oldest
// first.
func (f *fixture) auditActions(t *testing.T, actions ...string) []string {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT action FROM outpost_audit ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(actions, a) {
			out = append(out, a)
		}
	}
	return out
}
