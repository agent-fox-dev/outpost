package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// delegationFixture is a NewShared server that records every exchange,
// without an item loop, its workspace taking items: A owns the work, B, C
// and D are the other members.
type delegationFixture struct {
	*shareFixture
	members int
}

func newDelegationFixture(t *testing.T) *delegationFixture {
	t.Helper()
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	noLoop := servertest.WithOptions(func(o *server.Options) { o.ItemTick = -1 })
	f := &delegationFixture{shareFixture: &shareFixture{servertest.NewShared(t, servertest.WithRecorder(), noLoop)}}
	if _, err := f.DB().SqlDB.Exec(`UPDATE outpost_workspaces SET spec_root = 1, items_allowed = 1, items_reason = ''`); err != nil {
		t.Fatal(err)
	}
	return f
}

// item creates an unplanned item of A and answers its number.
func (f *delegationFixture) item(t *testing.T) string {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/items", f.A.Key,
		map[string]any{"workspace": f.Workspace, "kind": "change", "title": "Greet", "text": "Greet the reader", "plan": false})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: %d %s", r.Status, r.Body)
	}
	var v struct{ Number int64 }
	r.JSON(t, &v)
	return num(v.Number)
}

// offer has A offer the work (tasks or items) n to B and answers the
// offer's id.
func (f *delegationFixture) offer(t *testing.T, kind, n string) string {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/"+kind+"/"+n+"/offer", f.A.Key, map[string]any{"to": "b"})
	if r.Status != http.StatusCreated {
		t.Fatalf("offering %s %s to b: %d %s", kind, n, r.Status, r.Body)
	}
	var v struct{ ID string }
	r.JSON(t, &v)
	return v.ID
}

// leftTask is an idle task whose owner, a member made for it, left the
// team.
func (f *delegationFixture) leftTask(t *testing.T) string {
	t.Helper()
	f.members++
	login := fmt.Sprintf("leaver%d", f.members)
	id, key := f.MakeMember(t, login)
	f.ConnectAccount(t, key, "claude-code", "api_key", login+"-key")
	n := f.CreateTask(t, key, "say hi")
	f.WaitState(t, n, "idle")
	if r := f.Do(t, http.MethodDelete, "/api/v1/team/members/"+id, f.Admin.Key, nil); r.Status/100 != 2 {
		t.Fatalf("removing %s: %d %s", login, r.Status, r.Body)
	}
	return num(n)
}

func TestDelegationCommands(t *testing.T) {
	// Serial: the fixture sets AK_CONFIG_DIR with t.Setenv, as the CLI reads it.
	f := newDelegationFixture(t)
	file := textFile(t, "Greet the reader")
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"tasks offer", func(t *testing.T) fixture {
			n := num(f.idleTask(t, "say 1"))
			return fixture{args: []string{"tasks", "offer", n, "b"}, key: f.A.Key, method: http.MethodPost,
				path: "/api/v1/tasks/" + n + "/offer", body: `{"to":"b"}`, names: " sent to b"}
		}},
		{"items offer", func(t *testing.T) fixture {
			n := f.item(t)
			return fixture{args: []string{"items", "offer", n, "b"}, key: f.A.Key, method: http.MethodPost,
				path: itemPath(n, "/offer"), body: `{"to":"b"}`, names: " sent to b"}
		}},
		{"offers withdraw", func(t *testing.T) fixture {
			id := f.offer(t, "items", f.item(t))
			return fixture{args: []string{"offers", "withdraw", id}, key: f.A.Key, method: http.MethodPost,
				path: "/api/v1/offers/" + id + "/withdraw", names: "offer " + id + " withdrawn"}
		}},
		{"tasks reassign", func(t *testing.T) fixture {
			n := f.leftTask(t)
			return fixture{args: []string{"tasks", "reassign", n, "b"}, key: f.Admin.Key, method: http.MethodPatch,
				path: "/api/v1/tasks/" + n, body: `{"owner":"b"}`, names: "task " + n + " is owned by b"}
		}},
		{"tasks create --for", func(*testing.T) fixture {
			return fixture{args: []string{"tasks", "create", "--workspace", f.Workspace, "--agent", "claude-code", "--model", "sonnet", "--prompt", "p", "--for", "b"}, key: f.A.Key,
				method: http.MethodPost, path: "/api/v1/tasks", body: fmt.Sprintf(`{"workspace":%q,"agent":"claude-code","model":"sonnet","prompt":"p","for":"b"}`, f.Workspace),
				names: "Created task"}
		}},
		{"items create --for", func(*testing.T) fixture {
			return fixture{args: []string{"items", "create", f.Workspace, "--kind", "change", "--title", "t", "--text-file", file, "--for", "b"},
				key: f.A.Key, method: http.MethodPost, path: "/api/v1/items",
				body:  fmt.Sprintf(`{"workspace":%q,"kind":"change","title":"t","text":"Greet the reader","for":"b"}`, f.Workspace),
				names: " t"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, f.Server, tc.setup) })
	}

	// The offer's plain line names it.
	n := num(f.idleTask(t, "say 2"))
	code, stdout, stderr := run(t, f.URL, f.A.Key, "tasks", "offer", n, "c")
	id := strings.TrimSuffix(strings.TrimPrefix(stdout, "offer "), " sent to c\n")
	if code != 0 || len(id) != 36 || stdout != "offer "+id+" sent to c\n" {
		t.Fatalf("tasks offer printed %q (exit %d, stderr %q), want 'offer <id> sent to c'", stdout, code, stderr)
	}
}

func TestDelegationCommands_Errors(t *testing.T) {
	// Serial: the fixture sets AK_CONFIG_DIR with t.Setenv, as the CLI reads it.
	f := newDelegationFixture(t)
	file := textFile(t, "Greet the reader")
	task := num(f.idleTask(t, "say 1"))
	open := f.item(t)
	f.offer(t, "items", open)
	declined := f.offer(t, "tasks", task)
	f.answer(t, declined, "no")
	running := f.leftTask(t)
	if _, err := f.DB().SqlDB.Exec(`UPDATE outpost_tasks SET state = 'working' WHERE number = ?`, running); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		key     string
		args    []string
		message string
	}{
		{"offering to yourself", f.A.Key, []string{"tasks", "offer", task, "a"}, "cannot offer to yourself"},
		{"offering an offered item", f.A.Key, []string{"items", "offer", open, "c"}, "an offer is already open"},
		{"withdrawing a declined offer", f.A.Key, []string{"offers", "withdraw", declined}, "offer is declined"},
		{"reassigning a running task", f.Admin.Key, []string{"tasks", "reassign", running, "b"}, "task is running"},
		{"creating a task for nobody", f.A.Key, []string{"tasks", "create", "--workspace", f.Workspace, "--agent", "claude-code", "--model", "sonnet", "--prompt", "p", "--for", "nobody"}, "member not found"},
		{"creating an item for yourself", f.A.Key, []string{"items", "create", f.Workspace, "--kind", "change", "--title", "t",
			"--text-file", file, "--for", "a"}, "cannot offer to yourself"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, _ := run(t, f.URL, tc.key, tc.args...)
			if code != 1 || !strings.Contains(stdout, tc.message) {
				t.Fatalf("exit code %d, stdout\n%s\nwant 1 and %q", code, stdout, tc.message)
			}
		})
	}
}

// answer has B answer the request of the offer.
func (f *delegationFixture) answer(t *testing.T, offer, answer string) {
	t.Helper()
	var request string
	if err := f.DB().SqlDB.QueryRow(`SELECT request_id FROM outpost_offers WHERE id = ?`, offer).Scan(&request); err != nil {
		t.Fatal(err)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/requests/"+request+"/answer", f.B.Key, map[string]any{"answer": answer}); r.Status != http.StatusOK {
		t.Fatalf("b answering %s: %d %s", answer, r.Status, r.Body)
	}
}
