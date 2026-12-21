package items_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// newPlanFixture is the fixture with the item loop ticking every 50 ms,
// the fake agent as claude on the engine's PATH, and a claude-code account
// of A.
func newPlanFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	tick := servertest.WithOptions(func(o *server.Options) { o.ItemTick = 50 * time.Millisecond })
	f := newFixture(t, append([]servertest.Option{tick}, opts...)...)
	f.local.PathDirs(agenttest.Install(t))
	f.ConnectAccount(t, f.a.Key, "claude-code", "api_key", "mine")
	return f
}

// eventually polls cond until it holds, failing the test after timeout.
func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// home is the directory of item n's HOME on the local engine.
func (f *fixture) home(n int64) string {
	return filepath.Join(f.volumes, items.Volume(n), "home")
}

// script writes a file of the fake agent's in item n's HOME.
func (f *fixture) script(t *testing.T, n int64, name string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := v.(string); ok {
		data = []byte(s)
	}
	if err := os.MkdirAll(f.home(n), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home(n), name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// prompts are the prompts the fake agent took in item n's sessions.
func (f *fixture) prompts(n int64) []string {
	data, _ := os.ReadFile(filepath.Join(f.home(n), agenttest.PromptsFile))
	var out []string
	for _, p := range strings.Split(string(data), "\n\x1e\n") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// containersOf are the containers of item n's sessions.
func (f *fixture) containersOf(n int64) []enginetest.ContainerRecord {
	var out []enginetest.ContainerRecord
	for _, c := range f.local.Containers() {
		if strings.HasPrefix(c.Name, items.Volume(n)+"-") {
			out = append(out, c)
		}
	}
	return out
}

// execsOf are the execs in the containers of item n's sessions.
func (f *fixture) execsOf(n int64) []enginetest.ExecRecord {
	ids := map[string]bool{}
	for _, c := range f.containersOf(n) {
		ids[c.ID] = true
	}
	var out []enginetest.ExecRecord
	for _, e := range f.local.Execs() {
		if ids[e.ContainerID] {
			out = append(out, e)
		}
	}
	return out
}

// claudeExecs are the agent's execs of item n's sessions.
func (f *fixture) claudeExecs(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if len(e.Cmd) > 0 && e.Cmd[0] == "claude" {
			out = append(out, e)
		}
	}
	return out
}

// sessions counts item n's sessions of the step.
func (f *fixture) sessions(t *testing.T, n int64, step items.Step) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ? AND step = ?`, n, string(step))
}

// failedDecisions are the bodies of item n's open session_failed
// decisions to the member, whose options are retry, abandon and take_over.
func (f *fixture) failedDecisions(t *testing.T, n int64, to string) []string {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT body, options FROM outpost_asks WHERE type = 'decision' AND kind = 'session_failed'
		AND item_ref = ? AND state = 'open' AND to_id = ?`, strconv.FormatInt(n, 10), to)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body, options string
		if err := rows.Scan(&body, &options); err != nil {
			t.Fatal(err)
		}
		var opts []string
		if err := json.Unmarshal([]byte(options), &opts); err != nil || !slices.Equal(opts, []string{"retry", "abandon", "take_over"}) {
			t.Fatalf("a session_failed decision's options are %s, want retry, abandon, take_over", options)
		}
		out = append(out, body)
	}
	return out
}

// flag is the value after the argument in the command line, "" when the
// argument is absent.
func flag(cmd []string, name string) string {
	for i, a := range cmd {
		if a == name && i+1 < len(cmd) {
			return cmd[i+1]
		}
	}
	return ""
}

// planPrompt is the planner prompt of item n numbered number.
func planPrompt(n int64, number string) string {
	return "/af-spec /outpost/home/.outpost/item-" + strconv.FormatInt(n, 10) + ".md --unattended --number " + number +
		" --no-activate --result /outpost/home/.outpost/af-spec-result.json"
}

func (f *fixture) plan(t *testing.T, credential string, n int64) *servertest.Response {
	t.Helper()
	return f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/plan", credential, nil)
}

func TestPlan_Starts(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	f.exec(t, `UPDATE outpost_workspaces SET models = '{"planner":{"model":"claude-planner-1"}}' WHERE id = ?`, f.wID)
	one := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "Greet", "text": "Greet the reader", "plan": false})
	f.Do(t, http.MethodPost, "/api/v1/items/1/notes", f.b.Key, map[string]any{"text": "keep it small"})
	r := f.plan(t, f.a.Key, one.Number)
	var v itemView
	r.JSON(t, &v)
	if r.Status != http.StatusAccepted || v.State != items.StatePlanning {
		t.Fatalf("plan: status %d: %s", r.Status, r.Body)
	}
	eventually(t, 20*time.Second, "the planner ran", func() bool { return len(f.prompts(1)) > 0 })
	if !slices.Contains(f.repoW.Branches(), "item-1") {
		t.Fatalf("the repository's branches are %v, want item-1 among them", f.repoW.Branches())
	}
	execs := f.claudeExecs(1)
	if len(execs) == 0 {
		t.Fatal("no claude exec ran")
	}
	cmd := execs[0].Cmd
	if flag(cmd, "--permission-mode") != "bypassPermissions" || flag(cmd, "--model") != "claude-planner-1" || slices.Contains(cmd, "--settings") {
		t.Fatalf("the planner ran %q, want bypassPermissions, the planner model and no guard", cmd)
	}
	want := planPrompt(1, "02") + "\n\nNotes for this session; follow them:\n- b: keep it small"
	if got := f.prompts(1)[0]; got != want {
		t.Fatalf("the planner's prompt is %q, want %q", got, want)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_notes WHERE subject_kind = 'item' AND subject_ref = '1' AND state = 'delivered'`); n != 1 {
		t.Errorf("%d delivered notes of item 1, want 1", n)
	}
	text, err := os.ReadFile(filepath.Join(f.home(1), ".outpost", "item-1.md"))
	if err != nil || !strings.Contains(string(text), "Greet") || !strings.Contains(string(text), "Greet the reader") {
		t.Fatalf("item-1.md holds %q (%v), want the title and the text", text, err)
	}
	for _, e := range f.execsOf(1) {
		if e.Env["HOME"] != "/outpost/home" {
			t.Errorf("the exec %q ran with HOME %q, want /outpost/home", e.Cmd, e.Env["HOME"])
		}
	}
	wantError(t, f.plan(t, f.a.Key, one.Number), http.StatusConflict, "item is planning")

	// A defect is planned with --defect.
	defect := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "defect", "title": "Bug", "text": "It breaks", "plan": false})
	if r := f.plan(t, f.a.Key, defect.Number); r.Status != http.StatusAccepted {
		t.Fatalf("plan: status %d: %s", r.Status, r.Body)
	}
	eventually(t, 20*time.Second, "the defect's planner ran", func() bool { return len(f.prompts(defect.Number)) > 0 })
	if p := f.prompts(defect.Number)[0]; !strings.Contains(strings.SplitN(p, "\n", 2)[0], " --defect") {
		t.Fatalf("the defect's prompt %q lacks --defect", p)
	}

	// Without an account, no plan starts; an item created planning waits
	// with one notice until the owner connects one.
	bItem := f.create(t, f.b.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "B's", "text": "x", "plan": false})
	wantError(t, f.plan(t, f.b.Key, bItem.Number), http.StatusConflict, "connect an account for claude-code")
	waiting := f.create(t, f.b.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "Waits", "text": "x"})
	if waiting.State != items.StatePlanning {
		t.Fatalf("an item created to plan is %s, want planning", waiting.State)
	}
	time.Sleep(300 * time.Millisecond)
	if n := f.sessions(t, waiting.Number, items.StepPlanner); n != 0 {
		t.Fatalf("%d planner sessions of an item whose owner has no account", n)
	}
	waits := 0
	for _, s := range f.threadTexts(t, waiting.Number) {
		if s == "planning waits: connect an account for claude-code" {
			waits++
		}
	}
	if waits != 1 {
		t.Fatalf("the notice that planning waits was added %d times, want once", waits)
	}
	f.ConnectAccount(t, f.b.Key, "claude-code", "api_key", "b's")
	eventually(t, 5*time.Second, "the waiting item's planner started", func() bool { return f.sessions(t, waiting.Number, items.StepPlanner) > 0 })

	// A held item is not planned.
	paused := f.newItem(t, f.a, "w", "paused")
	f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(paused.Number, 10)+"/pause", f.a.Key, nil)
	wantError(t, f.plan(t, f.a.Key, paused.Number), http.StatusConflict, "item is paused")

	// Abandoning the item removes its planner's container.
	slow := f.newItem(t, f.a, "w", "slow")
	f.script(t, slow.Number, agenttest.AfSpecFile, agenttest.AfSpec{Sleep: 30})
	f.plan(t, f.a.Key, slow.Number)
	eventually(t, 20*time.Second, "the slow planner ran", func() bool { return len(f.prompts(slow.Number)) > 0 })
	// The branch is on the hub while the planner still works: Outpost
	// pushed it before the agent ran.
	if f.repoW.Head(items.Branch(slow.Number)) == "" {
		t.Fatalf("%s is not on the hub while its planner runs", items.Branch(slow.Number))
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(slow.Number, 10)+"/abandon", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandon: %d %s", r.Status, r.Body)
	}
	eventually(t, 2*time.Second, "the slow planner's container is removed", func() bool {
		for _, c := range f.containersOf(slow.Number) {
			if !c.Removed {
				return false
			}
		}
		return true
	})
	time.Sleep(200 * time.Millisecond)
	if d := f.failedDecisions(t, slow.Number, f.a.ID); len(d) != 0 {
		t.Fatalf("session_failed decisions %q after the abandon", d)
	}
	if f.sessions(t, slow.Number, items.StepReviewer) != 0 {
		t.Fatal("a reviewer started after the abandon")
	}
	if s := f.item(t, slow.Number).State; s != items.StateAbandoned {
		t.Fatalf("the slow item is %s, want abandoned", s)
	}

	// A planner model of another provider runs claude-code's default.
	f.exec(t, `UPDATE outpost_workspaces SET models = '{"planner":{"model":"o3","provider":"openai"}}' WHERE id = ?`, f.wID)
	other := f.newItem(t, f.a, "w", "other")
	f.plan(t, f.a.Key, other.Number)
	eventually(t, 20*time.Second, "the planner of another provider ran", func() bool { return len(f.claudeExecs(other.Number)) > 0 })
	if m := flag(f.claudeExecs(other.Number)[0].Cmd, "--model"); m != "" || slices.Contains(f.claudeExecs(other.Number)[0].Cmd, "--model") {
		t.Fatalf("the planner ran with --model %q, want none", m)
	}
	if !hasText(f.threadTexts(t, other.Number), "planner model o3 of provider openai cannot run an item session; using the default") {
		t.Fatalf("no notice of the provider: %q", f.threadTexts(t, other.Number))
	}
	f.exec(t, `UPDATE outpost_workspaces SET models = '{}' WHERE id = ?`, f.wID)
	plain := f.newItem(t, f.a, "w", "plain")
	f.plan(t, f.a.Key, plain.Number)
	eventually(t, 20*time.Second, "the planner without a model ran", func() bool { return len(f.claudeExecs(plain.Number)) > 0 })
	if slices.Contains(f.claudeExecs(plain.Number)[0].Cmd, "--model") {
		t.Fatalf("the planner ran %q, want no --model", f.claudeExecs(plain.Number)[0].Cmd)
	}

	// A spec the lane cannot drive refuses the plan.
	f.exec(t, `UPDATE outpost_workspaces SET spec_supported = 0, spec_problem = ? WHERE id = ?`, unsupported201, f.wID)
	refused := f.newItem(t, f.a, "w", "refused")
	wantError(t, f.plan(t, f.a.Key, refused.Number), http.StatusConflict, unsupported201)
	wantError(t, f.Do(t, http.MethodPatch, "/api/v1/items/1", f.a.Key, map[string]any{"mode": "auto"}), http.StatusBadRequest, "items run in full mode")
}

func TestPlan_Parley(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	repo.Commit(t, gitrepo.DefaultBranch, basePackage, "add the spec root")
	p.SetPolicy("web", fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{
		Checks: []string{"outpost-gate", "outpost-review", "outpost-release"}, FreshChecks: true,
	}})
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": "web", "hub": "parley", "repo": "web", "hub_url": p.URL(), "credential": p.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": "registry.test/outpost/web:1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering web: %d %s", r.Status, r.Body)
	}
	n := f.create(t, f.a.Key, map[string]any{"workspace": "web", "kind": "feature", "title": "Greet", "text": "x"}).Number
	eventually(t, 20*time.Second, "the planner ran", func() bool { return len(f.prompts(n)) > 0 })
	fork := p.Repo("web--i" + strconv.FormatInt(n, 10))
	if fork == nil || !slices.Contains(fork.Branches(), items.Branch(n)) {
		t.Fatalf("no fork web--i%d holding %s", n, items.Branch(n))
	}
}

func TestPlan_Written(t *testing.T) {
	t.Parallel()
	// The hub takes pushes only with its credential, which the agent never
	// holds.
	f := newPlanFixture(t)
	repo := gitrepo.New(t)
	repo.Commit(t, "main", basePackage, "add the spec root")
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo, gitrepo.WithCredential("", "hub-secret"))
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": "locked", "hub": "git", "repo": srv.RepoURL(), "default_branch": "main", "credential": "hub-secret",
		"health_command": "test -f README.md", "image": "registry.test/outpost/app:1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering locked: %d %s", r.Status, r.Body)
	}
	n := f.create(t, f.a.Key, map[string]any{"workspace": "locked", "kind": "feature", "title": "Greet", "text": "x"}).Number
	eventually(t, 20*time.Second, "the package is recorded", func() bool { return f.item(t, n).Package != nil })
	it := f.item(t, n)
	head := repo.Head(items.Branch(n))
	if p := it.Package; p.SpecID != "02" || p.SpecName != "greeting" || p.SpecDir != ".specs/02_greeting" || p.Status != "draft" || p.Head != head {
		t.Fatalf("the item's package is %+v, want 02_greeting, draft, head %s", p, head)
	}
	if it.State != items.StatePlanning {
		t.Fatalf("the item is %s, want planning", it.State)
	}
	validated := false
	for _, e := range f.execsOf(n) {
		if strings.Join(e.Cmd, " ") == "speca 02 --validate" && e.Workdir == "/outpost/check" {
			validated = true
		}
	}
	if !validated {
		t.Fatal("no exec ran speca 02 --validate in /outpost/check")
	}
	// The agent's own push was refused; Outpost's, with the hub's
	// credential, went through.
	var result map[string]any
	data, _ := os.ReadFile(filepath.Join(f.home(n), ".outpost", "af-spec-result.json"))
	if err := json.Unmarshal(data, &result); err != nil || result["outcome"] != "push_failed" {
		t.Fatalf("the planner's result is %s, want push_failed", data)
	}
	for _, e := range f.claudeExecs(n) {
		for k, v := range e.Env {
			if strings.Contains(v, "hub-secret") || strings.HasPrefix(k, "GIT_CONFIG") {
				t.Fatalf("the agent's exec holds %s, the hub's credential", k)
			}
		}
	}
	eventually(t, 20*time.Second, "a reviewer session started", func() bool { return f.sessions(t, n, items.StepReviewer) > 0 })
	var planner string
	if err := f.DB().SqlDB.QueryRow(`SELECT container_id FROM outpost_item_sessions WHERE item_number = ? AND step = 'planner'`, n).
		Scan(&planner); err != nil {
		t.Fatal(err)
	}
	if !removed(f.local, planner) {
		t.Errorf("the planner's container %s was left", planner)
	}

	// A package left uncommitted is no package.
	dirty := f.newItem(t, f.a, "w", "dirty").Number
	f.script(t, dirty, agenttest.AfSpecFile, agenttest.AfSpec{Dirty: true})
	f.plan(t, f.a.Key, dirty)
	eventually(t, 20*time.Second, "the dirty planner failed", func() bool { return len(f.failedDecisions(t, dirty, f.a.ID)) > 0 })
	if body := f.failedDecisions(t, dirty, f.a.ID)[0]; !strings.Contains(body, "no package on the pushed head") {
		t.Fatalf("the decision's body is %q", body)
	}
	if f.sessions(t, dirty, items.StepReviewer) != 0 {
		t.Fatal("a reviewer started on a package left uncommitted")
	}
	// Its retry starts from a clean working copy, as af-spec requires.
	f.script(t, dirty, agenttest.AfSpecFile, agenttest.AfSpec{})
	f.answerFailed(t, dirty, "retry")
	eventually(t, 20*time.Second, "the retried planner's package is recorded", func() bool { return f.item(t, dirty).Package != nil })
}

func TestPlan_NoPackage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		script   agenttest.AfSpec
		validate string
		reason   string
	}{
		{"no result", agenttest.AfSpec{NoResult: true}, "", "the planner left no result"},
		{"refused", agenttest.AfSpec{Outcome: "refused_dirty", Reason: "the working tree has uncommitted changes"}, "",
			"af-spec refused: the working tree has uncommitted changes"},
		{"invalid", agenttest.AfSpec{}, "C5", "package 02 does not validate: C5"},
		{"no package", agenttest.AfSpec{Fixture: "none"}, "", "no package 02 on item-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPlanFixture(t)
			n := f.newItem(t, f.a, "w", "one").Number
			f.script(t, n, agenttest.AfSpecFile, c.script)
			if c.validate != "" {
				f.script(t, n, agenttest.ValidateFile, c.validate)
			}
			f.plan(t, f.a.Key, n)
			eventually(t, 20*time.Second, "the planner failed", func() bool { return len(f.failedDecisions(t, n, f.a.ID)) > 0 })
			bodies := f.failedDecisions(t, n, f.a.ID)
			if len(bodies) != 1 || !strings.Contains(bodies[0], c.reason) {
				t.Fatalf("session_failed decisions %q, want one holding %q", bodies, c.reason)
			}
			it := f.item(t, n)
			if it.State != items.StatePlanning || it.FailedStep != items.StepPlanner || it.Package != nil {
				t.Fatalf("the item is %s, failed step %q, package %+v; want planning, planner, none", it.State, it.FailedStep, it.Package)
			}
			time.Sleep(200 * time.Millisecond)
			if f.sessions(t, n, items.StepReviewer) != 0 {
				t.Fatal("a reviewer started")
			}
		})
	}
}

func TestPlan_AbandonAtTheSessionsEndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	n := f.newItem(t, f.a, "w", "racing").Number
	f.script(t, n, agenttest.AfSpecFile, agenttest.AfSpec{RemainingScopes: []agenttest.Scope{
		{Name: "later", Summary: "Later work", Text: "the rest"},
	}})
	// The planner's agent has ended; its session waits before it reads the
	// result, from which it splits the item and records the package.
	started, release := f.local.HoldExec("cat /outpost/home/.outpost/af-spec-result.json")
	defer release()
	f.plan(t, f.a.Key, n)
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting until the planner's session reads its result")
	}
	// The abandon's transaction commits in that window, before its stop
	// reaches the session, which then goes on with a context still live.
	move(t, f, n, items.EventAbandon)
	release()
	eventually(t, 20*time.Second, "the planner's session ended", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ? AND state = 'running'`, n) == 0
	})
	if d := f.failedDecisions(t, n, f.a.ID); len(d) != 0 {
		t.Fatalf("session_failed decisions %q after the abandon", d)
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE parent = ?`, n); c != 0 {
		t.Fatalf("%d items split from the abandoned item", c)
	}
	it := f.item(t, n)
	if it.State != items.StateAbandoned || it.Package != nil || it.FailedStep != "" {
		t.Fatalf("the item is %s, package %+v, failed step %q; want abandoned, no package, none", it.State, it.Package, it.FailedStep)
	}
	if due := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE number = ? AND step_due != ''`, n); due != 0 {
		t.Fatal("a step is due on the abandoned item")
	}
	time.Sleep(200 * time.Millisecond)
	if f.sessions(t, n, items.StepReviewer) != 0 {
		t.Fatal("a reviewer started after the abandon")
	}
}

// answer answers the item's open session_failed decision as A.
func (f *fixture) answerFailed(t *testing.T, n int64, option string) {
	t.Helper()
	var id string
	if err := f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_asks WHERE type = 'decision' AND kind = 'session_failed'
		AND item_ref = ? AND state = 'open'`, strconv.FormatInt(n, 10)).Scan(&id); err != nil {
		t.Fatalf("no open session_failed decision of item %d: %v", n, err)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", f.a.Key, map[string]any{"option": option}); r.Status != http.StatusOK {
		t.Fatalf("answering %s: %d %s", option, r.Status, r.Body)
	}
}

func TestSessionFailed_Answers(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	ctx := context.Background()

	// retry runs the planner again, with the number it reserved.
	n := f.newItem(t, f.a, "w", "one").Number
	f.script(t, n, agenttest.AfSpecFile, agenttest.AfSpec{NoResult: true})
	f.plan(t, f.a.Key, n)
	eventually(t, 20*time.Second, "the planner failed", func() bool { return len(f.failedDecisions(t, n, f.a.ID)) > 0 })
	f.script(t, n, agenttest.AfSpecFile, agenttest.AfSpec{})
	f.answerFailed(t, n, "retry")
	eventually(t, 20*time.Second, "the planner ran again", func() bool { return len(f.prompts(n)) == 2 })
	if got := f.prompts(n)[1]; got != planPrompt(n, "02") {
		t.Fatalf("the retried planner's prompt is %q", got)
	}
	eventually(t, 20*time.Second, "the package is recorded", func() bool { return f.item(t, n).Package != nil })

	// A reviewer's or an activation's failure is retried as itself.
	for _, step := range []items.Step{items.StepReviewer, items.StepActivation} {
		m := f.planning(t, string(step))
		f.speca.SetSpecaVersion("speca v2.0.1")
		if err := f.Items().StartSession(ctx, m, step); err != nil {
			t.Fatal(err)
		}
		f.speca.SetSpecaVersion(agenttest.DefaultSpecaVersion)
		before := f.sessions(t, m, items.StepPlanner)
		f.answerFailed(t, m, "retry")
		eventually(t, 20*time.Second, "the "+string(step)+" ran again", func() bool { return f.sessions(t, m, step) == 2 })
		if f.sessions(t, m, items.StepPlanner) != before {
			t.Fatalf("a planner ran on retrying the %s", step)
		}
	}

	// abandon abandons; take_over holds the item for the owner.
	gone := f.planning(t, "gone")
	f.speca.SetSpecaVersion("speca v2.0.1")
	_ = f.Items().StartSession(ctx, gone, items.StepReviewer)
	taken := f.planning(t, "taken")
	_ = f.Items().StartSession(ctx, taken, items.StepReviewer)
	f.speca.SetSpecaVersion(agenttest.DefaultSpecaVersion)
	f.answerFailed(t, gone, "abandon")
	if s := f.item(t, gone).State; s != items.StateAbandoned {
		t.Fatalf("after abandon the item is %s", s)
	}
	f.answerFailed(t, taken, "take_over")
	if h := f.item(t, taken).Hold; h != items.HoldTakenOver {
		t.Fatalf("after take_over the hold is %q", h)
	}
	url := f.workspaceRepoURL(t, "w")
	want := "taken over by a: push to " + items.Branch(taken) + " on " + url
	if !hasText(f.threadTexts(t, taken), want) {
		t.Fatalf("the thread %q lacks %q", f.threadTexts(t, taken), want)
	}

	// give-back reviews a valid package on the pushed head, else plans.
	path := "/api/v1/items/" + strconv.FormatInt(n, 10)
	move(t, f, n, items.EventTakeOver)
	planners := f.sessions(t, n, items.StepPlanner)
	reviewers := f.sessions(t, n, items.StepReviewer)
	if r := f.Do(t, http.MethodPost, path+"/give-back", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("give-back: %d %s", r.Status, r.Body)
	}
	eventually(t, 20*time.Second, "a reviewer ran on the given-back head", func() bool { return f.sessions(t, n, items.StepReviewer) > reviewers })
	if f.item(t, n).Hold != "" || f.sessions(t, n, items.StepPlanner) != planners {
		t.Fatalf("give-back with a package: hold %q, planners %d, want none and %d", f.item(t, n).Hold, f.sessions(t, n, items.StepPlanner), planners)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(taken, 10)+"/give-back", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("give-back: %d %s", r.Status, r.Body)
	}
	eventually(t, 20*time.Second, "the planner ran on a head without a package", func() bool {
		return f.sessions(t, taken, items.StepPlanner) > 0
	})
}

// workspaceRepoURL is the workspace's repository URL as registered.
func (f *fixture) workspaceRepoURL(t *testing.T, name string) string {
	t.Helper()
	var url string
	if err := f.DB().SqlDB.QueryRow(`SELECT repo FROM outpost_workspaces WHERE name = ?`, name).Scan(&url); err != nil {
		t.Fatal(err)
	}
	return url
}
