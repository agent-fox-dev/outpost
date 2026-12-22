package items_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegitlab"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// health is a health command a test scripts: each run logs the commit it
// ran on and takes the next verdict pushed, passing when there is none.
type health struct {
	dir string
	mu  sync.Mutex
	seq int
}

// fakeHealth writes a health command at an absolute path under the
// test's own directory, which the in-process engine runs on the host in
// the clone, and answers it with what scripts it.
func fakeHealth(t *testing.T) (string, *health) {
	t.Helper()
	h := &health{dir: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(h.dir, "queue"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
d=%q
git rev-parse HEAD >> "$d/log"
for f in $(ls "$d/queue" | sort); do
	if mv "$d/queue/$f" "$d/run.$$" 2>/dev/null; then
		code=$(head -n 1 "$d/run.$$")
		tail -n +2 "$d/run.$$"
		rm -f "$d/run.$$"
		exit "$code"
	fi
done
exit 0
`, h.dir)
	path := filepath.Join(h.dir, "health.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, h
}

// command is the health command's path.
func (h *health) command() string { return filepath.Join(h.dir, "health.sh") }

// push makes the next run exit with the code, printing the output.
func (h *health) push(t *testing.T, code int, output string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	name := filepath.Join(h.dir, "queue", fmt.Sprintf("%06d", h.seq))
	if err := os.WriteFile(name, []byte(strconv.Itoa(code)+"\n"+output), 0o644); err != nil {
		t.Fatal(err)
	}
}

// clear drops the verdicts pushed and not yet taken.
func (h *health) clear(t *testing.T) {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(h.dir, "queue"))
	for _, e := range entries {
		_ = os.Remove(filepath.Join(h.dir, "queue", e.Name()))
	}
}

// runs are the commits the command ran on, in order.
func (h *health) runs() []string {
	data, _ := os.ReadFile(filepath.Join(h.dir, "log"))
	return strings.Fields(string(data))
}

// landFixture is the plan fixture with the second Admin Y, the member C,
// and the Parley workspace p, each workspace's health command scripted.
type landFixture struct {
	*fixture
	y, c member
	// p is the Parley hub of the workspace p, whose repository is pRepo.
	p       *fakeparley.Hub
	pRepo   *gitrepo.Repo
	pID     string
	pHealth *health
}

func newLandFixture(t *testing.T, opts ...servertest.Option) *landFixture {
	t.Helper()
	f := &landFixture{fixture: newPlanFixture(t, opts...)}
	f.y.ID, f.y.Key = f.MakeAdmin(t, "y")
	f.y.Login = "y"
	f.c.ID, f.c.Key = f.MakeMember(t, "c")
	f.c.Login = "c"
	f.p, f.pRepo, f.pID, f.pHealth = f.parleyP(t)
	return f
}

// parleyP registers the Parley workspace p, its policy requiring the
// three checks, with a scripted health command.
func (f *fixture) parleyP(t *testing.T) (*fakeparley.Hub, *gitrepo.Repo, string, *health) {
	t.Helper()
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "p")
	p.SetPolicy("p", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{
		Checks: []string{"outpost-gate", "outpost-review", "outpost-release"}, FreshChecks: true,
	}})
	cmd, h := fakeHealth(t)
	id := f.registerWith(t, map[string]any{
		"name": "p", "hub": "parley", "repo": "p", "hub_url": p.URL(), "credential": p.Token(),
		"default_branch": "main", "health_command": cmd, "image": "registry.test/outpost/p:1",
	})
	return p, repo, id, h
}

// githubG registers the GitHub workspace g whose protection requires the
// checks given, accepting a weak policy when weak, with a scripted health
// command.
func (f *fixture) githubG(t *testing.T, checks []string, weak bool) (*fakegithub.Hub, *gitrepo.Repo, string, *health) {
	t.Helper()
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/g")
	g.SetProtection("acme/g", "main", &fakegithub.Protection{Contexts: checks})
	cmd, h := fakeHealth(t)
	body := map[string]any{
		"name": "g", "hub": "github", "repo": "acme/g", "hub_url": g.URL(), "credential": g.Token(),
		"default_branch": "main", "health_command": cmd, "image": "registry.test/outpost/g:1",
	}
	if weak {
		body["accept_weak_policy"] = true
	}
	return g, repo, f.registerWith(t, body), h
}

// gitlabL registers the GitLab workspace l, project grp/l, with the weak
// policy accepted and a health command that passes.
func (f *fixture) gitlabL(t *testing.T) (*fakegitlab.Hub, *gitrepo.Repo, string) {
	t.Helper()
	l := fakegitlab.New(t)
	repo := l.AddProject(t, "grp/l")
	return l, repo, f.registerWith(t, map[string]any{
		"name": "l", "hub": "gitlab", "repo": "grp/l", "hub_url": l.APIURL(), "credential": l.Token(),
		"default_branch": "main", "health_command": "true", "image": "registry.test/outpost/l:1", "accept_weak_policy": true,
	})
}

// gitQ registers the Git workspace q served by gitrepo, with a scripted
// health command.
func (f *fixture) gitQ(t *testing.T) (*gitrepo.Repo, string, *health) {
	t.Helper()
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	cmd, h := fakeHealth(t)
	return repo, f.registerWith(t, map[string]any{
		"name": "q", "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": cmd, "image": "registry.test/outpost/q:1",
	}), h
}

// registerWith registers a workspace as the Admin and answers its id.
func (f *fixture) registerWith(t *testing.T, body map[string]any) string {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("registering %s: %d %s", body["name"], r.Status, r.Body)
	}
	var v struct {
		ID string `json:"id"`
	}
	r.JSON(t, &v)
	return v.ID
}

// landing is an item to seed at landing.
type landing struct {
	// workspace is the workspace's id; repo its repository, where the
	// item's branch is committed.
	workspace string
	repo      *gitrepo.Repo
	// change is the item's change, 0 for none (Git); on Parley it is
	// added to the hub p as the change of the item's branch.
	change int
	p      *fakeparley.Hub
	// repairOf makes it a repair item of that item.
	repairOf int64
	// landingAt orders it; "" stamps the earliest time.
	landingAt string
	// files are committed on the item's branch; one file of its own when
	// nil.
	files map[string]string
}

// landingItem seeds the next item of A at landing on the workspace: its
// branch committed, version 1 at the branch's head with the gate and the
// review passed (hub version 1 on Parley), its change, and landing_at;
// and answers its number.
func (f *fixture) landingItem(t *testing.T, l landing) int64 {
	t.Helper()
	var n int64
	if err := f.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	files := l.files
	if files == nil {
		files = map[string]string{fmt.Sprintf("item-%d.txt", n): fmt.Sprintf("item %d\n", n)}
	}
	head := l.repo.Commit(t, fmt.Sprintf("item-%d", n), files, fmt.Sprintf("work of item %d", n))
	now := "2026-12-01T00:00:00.000Z"
	at := l.landingAt
	if at == "" {
		at = now
	}
	var change, hubVersion any
	if l.change != 0 {
		raw, _ := json.Marshal(map[string]any{"number": l.change, "url": fmt.Sprintf("https://hub.example/changes/%d", l.change), "draft": false})
		change = string(raw)
	}
	if l.p != nil {
		hubVersion = 1
		l.p.AddChange("p", fakeparley.Change{Number: l.change, State: "open", SourceWorkspace: "p",
			SourceBranch: fmt.Sprintf("item-%d", n), Version: 1, HeadSHA: head})
	}
	var repairOf any
	if l.repairOf != 0 {
		repairOf = l.repairOf
	}
	kind := "feature"
	if l.repairOf != 0 {
		kind = "defect"
	}
	f.exec(t, `INSERT INTO outpost_item_versions (item_number, version, sha, hub_version, gate, review, created_at)
		VALUES (?, 1, ?, ?, 'passed', 'passed', ?)`, n, head, hubVersion, now)
	f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, package_number,
		branch, base_sha, change, landing_at, repair_of, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'Build it', 'landing', ?, '02', ?, ?, ?, ?, ?, ?, ?)`,
		n, l.workspace, kind, "Item "+strconv.FormatInt(n, 10), f.a.ID, fmt.Sprintf("item-%d", n),
		l.repo.Head("main"), change, at, repairOf, now, now)
	return n
}

// landRequests are the changes of the land requests p received, in
// order.
func landRequests(p *fakeparley.Hub) []int {
	var out []int
	for _, r := range p.RequestsTo(fakeparley.RouteLand) {
		parts := strings.Split(r.Path, "/")
		n, _ := strconv.Atoi(parts[len(parts)-2])
		out = append(out, n)
	}
	return out
}

// workspaceRow is what the landing reads of a workspace.
type workspaceRow struct {
	State, Reason, HealthySHA string
	LandingItem               int64
}

func (f *fixture) workspaceRow(t *testing.T, id string) workspaceRow {
	t.Helper()
	var w workspaceRow
	if err := f.DB().SqlDB.QueryRow(`SELECT state, state_reason, healthy_sha, COALESCE(landing_item, 0)
		FROM outpost_workspaces WHERE id = ?`, id).Scan(&w.State, &w.Reason, &w.HealthySHA, &w.LandingItem); err != nil {
		t.Fatal(err)
	}
	return w
}

// openAdminDecisions are the open decisions of the kind about item n, by
// addressee, with their options.
func (f *fixture) openAdminDecisions(t *testing.T, n int64, kind string) map[string][]string {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT to_id, options FROM outpost_asks WHERE type = 'decision' AND kind = ?
		AND item_ref = ? AND state = 'open'`, kind, strconv.FormatInt(n, 10))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var to, options string
		if err := rows.Scan(&to, &options); err != nil {
			t.Fatal(err)
		}
		var opts []string
		_ = json.Unmarshal([]byte(options), &opts)
		out[to] = opts
	}
	return out
}

// answerAs answers the open decision of the kind about item n addressed
// to the member, with the option.
func (f *fixture) answerAs(t *testing.T, m member, n int64, kind, option string) *servertest.Response {
	t.Helper()
	var id string
	if err := f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_asks WHERE type = 'decision' AND kind = ? AND item_ref = ?
		AND state = 'open' AND to_id = ?`, kind, strconv.FormatInt(n, 10), m.ID).Scan(&id); err != nil {
		t.Fatalf("no open %s decision of item %d to %s: %v", kind, n, m.Login, err)
	}
	return f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", m.Key, map[string]any{"option": option})
}

// landOnce runs the loop's landing pass once and waits for it.
func (f *fixture) landOnce() {
	f.Items().LandOnce()
}
