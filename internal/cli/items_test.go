package cli_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// specRoot is a spec root holding the active package 01_base.
var specRoot = map[string]string{
	".specs/01_base/prd.md":            "---\nspec_id: \"01\"\nspec_name: \"base\"\ntitle: \"Base\"\nstatus: \"active\"\n---\n\n# Base\n\n## Intent\n\nThe base.\n",
	".specs/01_base/requirements.json": "{}\n",
	".specs/01_base/tasks.json":        "{}\n",
}

// itemFixture is a recording server without an item loop, with the fake
// speca in its images, the Git workspace w and the Parley workspace p
// (holding issue 7) both holding a spec root, the member mia with a
// claude-code account, the member bo and an Admin.
type itemFixture struct {
	s             *servertest.Server
	adminKey      string
	miaID, miaKey string
	tasks         int64
}

func newItemFixture(t *testing.T) *itemFixture {
	t.Helper()
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	noLoop := servertest.WithOptions(func(o *server.Options) { o.ItemTick = -1 })
	f := &itemFixture{s: servertest.New(t, servertest.WithRecorder(), noLoop)}
	f.s.LocalEngine().PathDirs(agenttest.InstallSpeca(t).Dir)
	_, f.adminKey = f.s.AdminKey(t)
	f.miaID, f.miaKey = f.s.MakeMember(t, "mia")
	f.s.MakeMember(t, "bo")
	f.s.ConnectAccount(t, f.miaKey, "claude-code", "api_key", "mine")

	repo := gitrepo.New(t)
	repo.Commit(t, "main", specRoot, "add the spec root")
	f.register(t, workspaceBody("w", "git", gitrepo.ServeHTTP(t, "127.0.0.1:0", repo).RepoURL()))

	p := fakeparley.New(t)
	p.AddWorkspace(t, "p").Commit(t, gitrepo.DefaultBranch, specRoot, "add the spec root")
	p.SetPolicy("p", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: hub.Checks, FreshChecks: true}})
	p.AddIssue("p", fakeparley.Issue{Number: 7, Title: "Fix y", Body: "y breaks"})
	body := workspaceBody("p", "parley", "p")
	body["hub_url"], body["credential"] = p.URL(), p.Token()
	f.register(t, body)
	return f
}

func (f *itemFixture) register(t *testing.T, body map[string]any) {
	t.Helper()
	if r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.adminKey, body); r.Status != http.StatusCreated {
		t.Fatalf("registering workspace %v: status %d: %s", body["name"], r.Status, r.Body)
	}
}

// item creates an unplanned item of mia on w, its hold set when given,
// and answers its number and the line show prints of it.
func (f *itemFixture) item(t *testing.T, hold string) (string, string) {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/items", f.miaKey,
		map[string]any{"workspace": "w", "kind": "feature", "title": "Greet", "text": "Greet the reader", "plan": false})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: %d %s", r.Status, r.Body)
	}
	var v struct{ Number int64 }
	r.JSON(t, &v)
	if hold != "" {
		if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_items SET hold = ? WHERE number = ?`, hold, v.Number); err != nil {
			t.Fatal(err)
		}
	}
	n := strconv.FormatInt(v.Number, 10)
	return n, n + " new Greet"
}

// task stores a task of mia on w and answers its number.
func (f *itemFixture) task(t *testing.T) string {
	t.Helper()
	f.tasks++
	var wID string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT id FROM outpost_workspaces WHERE name = 'w'`).Scan(&wID); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if _, err := f.s.DB().SqlDB.Exec(`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model,
		prompt, owner_id, account_id, state, created_at) VALUES (?, ?, 't', ?, 'main', ?, 'claude-code', 'm', 'add x', ?, 'acct', 'idle', ?)`,
		id, f.tasks, wID, fmt.Sprintf("outpost/%d", f.tasks), f.miaID, "2026-12-01T00:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB().SqlDB.Exec(`INSERT INTO outpost_transcript (task_id, seq, at, kind, author, data)
		VALUES (?, 1, '2026-12-01T00:00:00.000Z', 'user', ?, '{"text":"add x"}')`, id, f.miaID); err != nil {
		t.Fatal(err)
	}
	return strconv.FormatInt(f.tasks, 10)
}

// textFile writes the text to a file and answers its path.
func textFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "item.md")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func itemPath(n, rest string) string { return "/api/v1/items/" + n + rest }

func TestItemCommands(t *testing.T) {
	f := newItemFixture(t)
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"create", func(t *testing.T) fixture {
			return fixture{args: []string{"items", "create", "w", "--kind", "feature", "--title", "t", "--text-file", textFile(t, "do t\n"), "--no-plan"},
				key: f.miaKey, method: http.MethodPost, path: "/api/v1/items",
				body: `{"workspace":"w","kind":"feature","title":"t","text":"do t\n","plan":false}`, names: " new t"}
		}},
		{"create from an issue", func(*testing.T) fixture {
			return fixture{args: []string{"items", "create", "p", "--kind", "defect", "--issue", "7", "--no-plan-approval", "--no-plan"},
				key: f.miaKey, method: http.MethodPost, path: "/api/v1/items",
				body: `{"workspace":"p","kind":"defect","issue":7,"plan_approval":false,"plan":false}`, names: " new Fix y"}
		}},
		{"create from a package", func(*testing.T) fixture {
			return fixture{args: []string{"items", "create", "w", "--kind", "change", "--package", "01"},
				key: f.miaKey, method: http.MethodPost, path: "/api/v1/items",
				body: `{"workspace":"w","kind":"change","package":"01"}`, names: " ready Base"}
		}},
		{"import", func(*testing.T) fixture {
			return fixture{args: []string{"items", "import", "p", "7", "--kind", "defect"},
				key: f.miaKey, method: http.MethodPost, path: "/api/v1/items",
				body: `{"workspace":"p","kind":"defect","issue":7}`, names: " planning Fix y"}
		}},
		{"list", func(t *testing.T) fixture {
			_, line := f.item(t, "")
			return fixture{args: []string{"items", "list", "--state", "new", "--mine"}, key: f.miaKey, method: http.MethodGet,
				path: "/api/v1/items", query: "mine=true&state=new", names: line}
		}},
		{"show", func(t *testing.T) fixture {
			n, line := f.item(t, "")
			return fixture{args: []string{"items", "show", n}, key: f.miaKey, method: http.MethodGet, path: itemPath(n, ""), names: line}
		}},
		{"plan", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			return fixture{args: []string{"items", "plan", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/plan"),
				names: n + " planning Greet"}
		}},
		{"pause", func(t *testing.T) fixture {
			n, line := f.item(t, "")
			return fixture{args: []string{"items", "pause", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/pause"),
				names: line + " (paused)"}
		}},
		{"resume", func(t *testing.T) fixture {
			n, line := f.item(t, "paused")
			return fixture{args: []string{"items", "resume", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/resume"), names: line}
		}},
		{"abandon", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			return fixture{args: []string{"items", "abandon", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/abandon"),
				names: n + " abandoned Greet"}
		}},
		{"give-back", func(t *testing.T) fixture {
			n, line := f.item(t, "taken_over")
			return fixture{args: []string{"items", "give-back", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/give-back"), names: line}
		}},
		{"reassign", func(t *testing.T) fixture {
			n, line := f.item(t, "")
			return fixture{args: []string{"items", "reassign", n, "bo"}, key: f.adminKey, method: http.MethodPatch, path: itemPath(n, ""),
				body: `{"owner":"bo"}`, names: line}
		}},
		{"note", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			return fixture{args: []string{"items", "note", n, "keep it small"}, key: f.miaKey, method: http.MethodPost,
				path: itemPath(n, "/notes"), body: `{"text":"keep it small"}`, names: "item " + n}
		}},
		{"thread", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			return fixture{args: []string{"items", "thread", n}, key: f.miaKey, method: http.MethodGet, path: itemPath(n, "/thread"),
				names: "created by mia"}
		}},
		{"tasks promote", func(t *testing.T) fixture {
			n := f.task(t)
			return fixture{args: []string{"tasks", "promote", n, "--kind", "feature", "--title", "t", "--no-plan"}, key: f.miaKey,
				method: http.MethodPost, path: "/api/v1/tasks/" + n + "/promote", body: `{"kind":"feature","title":"t","plan":false}`,
				names: " new t"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, f.s, tc.setup) })
	}

	// list prints one line per item.
	_, line := f.item(t, "")
	code, stdout, stderr := run(t, f.s.URL, f.miaKey, "items", "list", "--workspace", "w", "--state", "new")
	if code != 0 || !strings.Contains(stdout, line+"\n") {
		t.Fatalf("items list: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	_, out, _ := run(t, f.s.URL, f.miaKey, "items", "list", "--workspace", "w", "--state", "new", "--json")
	if err := json.Unmarshal([]byte(out), &page); err != nil || strings.Count(stdout, "\n") != len(page.Items) {
		t.Fatalf("items list printed %d lines for %d items:\n%s", strings.Count(stdout, "\n"), len(page.Items), stdout)
	}

	// A large number prints whole.
	n, _ := f.item(t, "")
	if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_items SET number = 1000000 WHERE number = ?`, n); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := run(t, f.s.URL, f.miaKey, "items", "show", "1000000"); code != 0 || !strings.HasPrefix(stdout, "1000000 new ") {
		t.Fatalf("items show 1000000: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

func TestItemCommands_Errors(t *testing.T) {
	f := newItemFixture(t)
	file := textFile(t, "x")
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"items", "create", "w", "--kind", "chore", "--title", "t", "--text-file", file}, "kind must be feature, defect or change"},
		{[]string{"items", "plan", "9"}, "item not found"},
	} {
		code, stdout, _ := run(t, f.s.URL, f.miaKey, tc.args...)
		if code != 1 || !strings.Contains(stdout, tc.message) {
			t.Fatalf("%v: exit %d, stdout\n%s\nwant 1 and %q", tc.args, code, stdout, tc.message)
		}
	}
	mark := len(f.s.Recorder.Exchanges())
	for _, args := range [][]string{
		{"items", "create", "w", "--kind", "feature", "--title", "t"},
		{"items", "create", "w", "--kind", "feature", "--title", "t", "--text-file", file, "--issue", "7"},
	} {
		if code, stdout, stderr := run(t, f.s.URL, f.miaKey, args...); code != 2 {
			t.Fatalf("%v: exit %d, want 2\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
		}
	}
	if sent := len(f.s.Recorder.Exchanges()) - mark; sent != 0 {
		t.Fatalf("a refused command sent %d requests", sent)
	}
}

// readyItem creates an item of mia on w from the package 01, ready, and
// answers its number.
func (f *itemFixture) readyItem(t *testing.T) string {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/items", f.miaKey, map[string]any{"workspace": "w", "kind": "change", "package": "01"})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: %d %s", r.Status, r.Body)
	}
	var v struct{ Number int64 }
	r.JSON(t, &v)
	return strconv.FormatInt(v.Number, 10)
}

func TestImplementCommands(t *testing.T) {
	f := newItemFixture(t)
	f.s.LocalEngine().PathDirs(agenttest.Install(t))
	var remote string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT repo FROM outpost_workspaces WHERE name = 'w'`).Scan(&remote); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"implement", func(t *testing.T) fixture {
			n := f.readyItem(t)
			return fixture{args: []string{"items", "implement", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/implement"),
				names: "item " + n + " implementing"}
		}},
		{"versions", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			for i, sha := range []string{"0123456789abcdef", "fedcba9876543210"} {
				if _, err := f.s.DB().SqlDB.Exec(`INSERT INTO outpost_item_versions (item_number, version, sha, gate, review, created_at)
					VALUES (?, ?, ?, ?, 'pending', '2026-12-01T00:00:00.000Z')`, n, i+1, sha, []string{"failed", "passed"}[i]); err != nil {
					t.Fatal(err)
				}
			}
			return fixture{args: []string{"items", "versions", n}, key: f.miaKey, method: http.MethodGet, path: itemPath(n, "/versions"),
				names: "1 0123456 gate failed review pending\n2 fedcba9 gate passed review pending\n"}
		}},
		{"land", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			// A landing item of a green workspace whose tip passed the
			// health command, the only one: the setup runs once per run of
			// the command.
			if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_items SET state = 'abandoned' WHERE state = 'landing'`); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_items SET state = 'landing' WHERE number = ?`, n); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_workspaces SET healthy_sha = ? WHERE name = 'w'`, f.headOf(t, "w")); err != nil {
				t.Fatal(err)
			}
			return fixture{args: []string{"items", "land", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/land"),
				names: "item " + n + " landing"}
		}},
		{"takeover", func(t *testing.T) fixture {
			n, _ := f.item(t, "")
			return fixture{args: []string{"items", "takeover", n}, key: f.miaKey, method: http.MethodPost, path: itemPath(n, "/takeover"),
				names: "git push " + remote + " HEAD:item-" + n}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, f.s, tc.setup) })
	}
}

func TestImplementCommands_Errors(t *testing.T) {
	f := newItemFixture(t)
	n, _ := f.item(t, "")
	code, stdout, _ := run(t, f.s.URL, f.miaKey, "items", "implement", n)
	if code != 1 || !strings.Contains(stdout, "item is new") {
		t.Fatalf("items implement %s: exit %d, stdout\n%s\nwant 1 and item is new", n, code, stdout)
	}
	code, stdout, _ = run(t, f.s.URL, f.miaKey, "items", "land", n)
	if code != 1 || !strings.Contains(stdout, "item is new") {
		t.Fatalf("items land %s: exit %d, stdout\n%s\nwant 1 and item is new", n, code, stdout)
	}
}

// headOf is the head of the default branch of the workspace's repository.
func (f *itemFixture) headOf(t *testing.T, workspace string) string {
	t.Helper()
	var remote string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT repo FROM outpost_workspaces WHERE name = ?`, workspace).Scan(&remote); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "ls-remote", remote, "refs/heads/main")
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-remote %s: %v", remote, err)
	}
	return strings.Fields(string(out))[0]
}
