package items_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// object and agree are reviews of the fake reviewer.
func object(texts ...string) agenttest.ReviewAnswer {
	a := agenttest.ReviewAnswer{Verdict: "object"}
	for _, t := range texts {
		a.Findings = append(a.Findings, agenttest.ReviewFinding{Text: t})
	}
	return a
}

var agree = agenttest.ReviewAnswer{Verdict: "agree"}

// planDecision is an item's decision plan as stored.
type planDecision struct {
	ID, Title, Body, To, State string
}

// planDecisions are item n's plan decisions, oldest first.
func (f *fixture) planDecisions(t *testing.T, n int64) []planDecision {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT id, text, body, to_id, state FROM outpost_asks
		WHERE type = 'decision' AND kind = 'plan' AND item_ref = ? ORDER BY created_at, rowid`, strconv.FormatInt(n, 10))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []planDecision
	for rows.Next() {
		var d planDecision
		if err := rows.Scan(&d.ID, &d.Title, &d.Body, &d.To, &d.State); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// openPlans counts item n's open plan decisions.
func (f *fixture) openPlans(t *testing.T, n int64) int {
	t.Helper()
	c := 0
	for _, d := range f.planDecisions(t, n) {
		if d.State == "open" {
			c++
		}
	}
	return c
}

// answerPlan answers item n's open plan decision as A.
func (f *fixture) answerPlan(t *testing.T, n int64, option, comment string) {
	t.Helper()
	var id string
	for _, d := range f.planDecisions(t, n) {
		if d.State == "open" {
			id = d.ID
		}
	}
	if id == "" {
		t.Fatalf("no open plan decision of item %d", n)
	}
	body := map[string]any{"option": option}
	if comment != "" {
		body["comment"] = comment
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", f.a.Key, body); r.Status != http.StatusOK {
		t.Fatalf("answering %s: %d %s", option, r.Status, r.Body)
	}
}

// findingsFile is item n's findings file k as written.
func (f *fixture) findingsFile(t *testing.T, n int64, k int) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.home(n), ".outpost", "findings-"+strconv.Itoa(k)+".json"))
	if err != nil {
		t.Fatalf("findings file %d of item %d: %v", k, n, err)
	}
	var out []map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("findings file %d of item %d is %s: %v", k, n, data, err)
	}
	return out
}

// revisionPrompt is the revision prompt of the package with findings file k.
func revisionPrompt(k int) string {
	return "/af-spec .specs/02_greeting --unattended --findings /outpost/home/.outpost/findings-" + strconv.Itoa(k) +
		".json --no-activate --result /outpost/home/.outpost/af-spec-result.json"
}

// reviewItem creates an item of A in w with the reviews scripted and
// starts its planning.
func (f *fixture) reviewItem(t *testing.T, title string, reviews ...agenttest.ReviewAnswer) int64 {
	t.Helper()
	n := f.newItem(t, f.a, "w", title).Number
	f.script(t, n, agenttest.ReviewFile, reviews)
	if r := f.plan(t, f.a.Key, n); r.Status != http.StatusAccepted {
		t.Fatalf("plan: %d %s", r.Status, r.Body)
	}
	return n
}

func TestReview_Runs(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	f.exec(t, `UPDATE outpost_workspaces SET models = '{"planner":{"model":"claude-planner-1"},"reviewer":{"model":"claude-reviewer-1"}}' WHERE id = ?`, f.wID)
	n := f.reviewItem(t, "one", agree)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	execs := f.claudeExecs(n)
	if len(execs) != 2 {
		t.Fatalf("%d claude execs, want the planner's and the reviewer's", len(execs))
	}
	reviewer := execs[1].Cmd
	if slices.Contains(reviewer, "--resume") || flag(reviewer, "--model") != "claude-reviewer-1" {
		t.Fatalf("the reviewer ran %q, want a fresh session on the reviewer model", reviewer)
	}
	prompt := f.prompts(n)[1]
	first, _, _ := strings.Cut(prompt, "\n")
	if first != "Review the specification package" {
		t.Fatalf("the reviewer's prompt begins %q", first)
	}
	for _, want := range []string{"/outpost/home/.outpost/item-" + strconv.FormatInt(n, 10) + ".md", ".specs/02_greeting",
		`{"verdict": "agree"|"object", "findings": [`} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the reviewer's prompt %q lacks %q", prompt, want)
		}
	}

	// An answer that cannot be read is asked once more, then fails.
	bad := f.reviewItem(t, "bad", agenttest.ReviewAnswer{Raw: "not json"}, agenttest.ReviewAnswer{Raw: "still not"})
	eventually(t, 30*time.Second, "the reviewer failed", func() bool { return len(f.failedDecisions(t, bad, f.a.ID)) > 0 })
	if body := f.failedDecisions(t, bad, f.a.ID)[0]; !strings.Contains(body, "the reviewer's answer could not be read") {
		t.Fatalf("the decision's body is %q", body)
	}
	if p := f.prompts(bad); len(p) != 3 {
		t.Fatalf("%d prompts, want the planner's and two reviews", len(p))
	}
	if it := f.item(t, bad); it.FailedStep != items.StepReviewer || it.State != items.StatePlanning {
		t.Fatalf("the item is %s with failed step %q", it.State, it.FailedStep)
	}

	// An item paused while its planner runs is reviewed only once resumed.
	paused := f.newItem(t, f.a, "w", "paused").Number
	f.script(t, paused, agenttest.AfSpecFile, agenttest.AfSpec{Sleep: 1})
	f.plan(t, f.a.Key, paused)
	eventually(t, 20*time.Second, "the planner runs", func() bool { return f.item(t, paused).Running })
	path := "/api/v1/items/" + strconv.FormatInt(paused, 10)
	if r := f.Do(t, http.MethodPost, path+"/pause", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("pause: %d %s", r.Status, r.Body)
	}
	eventually(t, 20*time.Second, "the planner finished", func() bool { return f.item(t, paused).Package != nil && !f.item(t, paused).Running })
	time.Sleep(300 * time.Millisecond)
	if f.sessions(t, paused, items.StepReviewer) != 0 {
		t.Fatal("a reviewer started on a paused item")
	}
	if r := f.Do(t, http.MethodPost, path+"/resume", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("resume: %d %s", r.Status, r.Body)
	}
	eventually(t, 2*time.Second, "the reviewer started", func() bool { return f.sessions(t, paused, items.StepReviewer) > 0 })
}

func TestReview_Rounds(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)

	// Two objections are revised; the agreement asks the owner.
	first := object("F1")
	first.Findings[0].Criterion, first.Findings[0].Task = "REQ-1.1", 1
	n := f.reviewItem(t, "rounds", first, object("F2"), agree)
	eventually(t, 60*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	if r, v := f.sessions(t, n, items.StepRevision), f.sessions(t, n, items.StepReviewer); r != 2 || v != 3 {
		t.Fatalf("%d revisions and %d reviews, want 2 and 3", r, v)
	}
	one := f.findingsFile(t, n, 1)
	if len(one) != 1 || one[0]["id"] != "R1-1" || one[0]["source"] != "review" || one[0]["text"] != "F1" ||
		one[0]["criterion"] != "REQ-1.1" || one[0]["task"] != nil {
		t.Fatalf("findings file 1 is %v, want R1-1 of source review with its criterion only", one)
	}
	two := f.findingsFile(t, n, 2)
	if len(two) != 1 || two[0]["id"] != "R2-1" || two[0]["text"] != "F2" {
		t.Fatalf("findings file 2 is %v, want R2-1", two)
	}
	prompts := f.prompts(n)
	if len(prompts) != 6 || prompts[2] != revisionPrompt(1) || prompts[4] != revisionPrompt(2) {
		t.Fatalf("the prompts are %q, want the revisions of findings 1 and 2 between the reviews", prompts)
	}

	// A third objection asks the owner, with the findings left.
	stuck := f.reviewItem(t, "stuck", object("O1"), object("O2"), object("O3 is still wrong"))
	eventually(t, 60*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, stuck) == 1 })
	time.Sleep(300 * time.Millisecond)
	if r, v := f.sessions(t, stuck, items.StepRevision), f.sessions(t, stuck, items.StepReviewer); r != 2 || v != 3 {
		t.Fatalf("%d revisions and %d reviews, want 2 and 3", r, v)
	}
	d := f.planDecisions(t, stuck)[0]
	if !strings.Contains(d.Body, "O3 is still wrong") || !strings.Contains(d.Body, "reviewer: object") {
		t.Fatalf("the plan decision's body %q lacks the objection left", d.Body)
	}
}

// protect adds a protected path to workspace ref as the Admin.
func (f *fixture) protect(t *testing.T, ref string, body map[string]any) {
	t.Helper()
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces/"+ref+"/protected", f.admin.Key, body); r.Status != http.StatusCreated {
		t.Fatalf("protecting %v: %d %s", body, r.Status, r.Body)
	}
}

func TestPlanDecision_Body(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	f.protect(t, "w", map[string]any{"glob": "docs/**", "approver": f.b.ID})
	f.protect(t, "w", map[string]any{"glob": "internal/x/**", "block": true})
	n := f.reviewItem(t, "git", agree)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	d := f.planDecisions(t, n)[0]
	if d.Title != "Plan for item 1: Greet the reader" || d.To != f.a.ID {
		t.Fatalf("the plan decision is %q to %s", d.Title, d.To)
	}
	var ref string
	if err := f.DB().SqlDB.QueryRow(`SELECT item_ref FROM outpost_asks WHERE id = ?`, d.ID).Scan(&ref); err != nil || ref != "1" {
		t.Fatalf("the decision's item_ref is %q (%v)", ref, err)
	}
	for _, want := range []string{".specs/02_greeting", "item-1", "Git has no changes", "internal/a/a.go", "docs/b.md",
		"docs/** (approver: b)", "reviewer: agree"} {
		if !strings.Contains(d.Body, want) {
			t.Errorf("the body %q lacks %q", d.Body, want)
		}
	}
	if strings.Contains(d.Body, "internal/x/**") {
		t.Errorf("the body %q names internal/x/**, which no touched file matches", d.Body)
	}

	// Abandoning the item cancels its plan decision.
	if r := f.Do(t, http.MethodPost, "/api/v1/items/1/abandon", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandon: %d %s", r.Status, r.Body)
	}
	if s := f.planDecisions(t, n)[0].State; s != "cancelled" {
		t.Fatalf("the plan decision is %s after the abandon", s)
	}

	// A long title is cut to 200 characters.
	long := f.newItem(t, f.a, "w", "long").Number
	f.script(t, long, agenttest.AfSpecFile, agenttest.AfSpec{Title: strings.Repeat("t", 300)})
	f.plan(t, f.a.Key, long)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, long) == 1 })
	if title := f.planDecisions(t, long)[0].Title; len([]rune(title)) != 200 || !strings.HasSuffix(title, "…") {
		t.Fatalf("the title is %d characters: %q", len([]rune(title)), title)
	}
}

func TestPlanDecision_Parley(t *testing.T) {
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
	rules := `[{"id":"","glob":"docs/**","approver_id":"` + f.b.ID + `","block":false,"origin":"hub","rule":"docs"}]`
	f.exec(t, `UPDATE outpost_workspaces SET hub_rules = ? WHERE name = 'web'`, rules)
	n := f.create(t, f.a.Key, map[string]any{"workspace": "web", "kind": "feature", "title": "Greet", "text": "x"}).Number
	f.script(t, n, agenttest.ReviewFile, []agenttest.ReviewAnswer{agree, agree})
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	changes := p.Changes("web")
	fork := "web--i" + strconv.FormatInt(n, 10)
	if len(changes) != 1 || changes[0].State != "draft" || changes[0].SourceWorkspace != fork || changes[0].SourceBranch != items.Branch(n) {
		t.Fatalf("the changes of web are %+v, want one draft from %s's %s", changes, fork, items.Branch(n))
	}
	d := f.planDecisions(t, n)[0]
	if !strings.Contains(d.Body, "#"+strconv.Itoa(changes[0].Number)) || !strings.Contains(d.Body, "docs/** (approver: b)") {
		t.Fatalf("the body %q lacks the change's number or the hub's rule", d.Body)
	}
	if c := f.item(t, n).Change; c == nil || c.Number != changes[0].Number || !c.Draft {
		t.Fatalf("the item's change is %+v", c)
	}

	// A revise asks again with the same change.
	f.answerPlan(t, n, "revise", "shorter")
	eventually(t, 30*time.Second, "the second plan decision is open", func() bool { return f.openPlans(t, n) == 1 && len(f.planDecisions(t, n)) == 2 })
	if got := len(p.RequestsTo(fakeparley.RouteCreateChange)); got != 1 {
		t.Fatalf("%d changes opened, want 1", got)
	}
}

func TestPlanDecision_GitHub(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/gh")
	repo.Commit(t, gitrepo.DefaultBranch, basePackage, "add the spec root")
	g.SetProtection("acme/gh", "main", &fakegithub.Protection{Contexts: []string{"outpost-gate", "outpost-review", "outpost-release"}})
	if r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": "gh", "hub": "github", "repo": "acme/gh", "hub_url": g.URL(), "credential": g.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": "registry.test/outpost/gh:1",
	}); r.Status != http.StatusCreated {
		t.Fatalf("registering gh: %d %s", r.Status, r.Body)
	}
	n := f.create(t, f.a.Key, map[string]any{"workspace": "gh", "kind": "feature", "title": "Greet", "text": "x"}).Number
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	pulls := g.Pulls("acme/gh")
	if len(pulls) != 1 || pulls[0].Head != items.Branch(n) || pulls[0].Base != "main" || !pulls[0].Draft {
		t.Fatalf("the pull requests are %+v, want one draft from %s to main", pulls, items.Branch(n))
	}
	if d := f.planDecisions(t, n)[0]; !strings.Contains(d.Body, "#"+strconv.Itoa(pulls[0].Number)) {
		t.Fatalf("the body %q lacks the pull request's number", d.Body)
	}
	if c := f.item(t, n).Change; c == nil || c.NodeID != pulls[0].NodeID || c.URL != pulls[0].URL {
		t.Fatalf("the item's change is %+v, want the pull request %+v", c, pulls[0])
	}
}

// gitOut runs git in the repository and answers its output.
func gitOut(t *testing.T, repo *gitrepo.Repo, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo.Dir}, args...)...)
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func TestPlanDecision_Answers(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)

	// approve activates the package on the item's branch.
	// The activation runs no agent: it needs no account of the owner.
	n := f.reviewItem(t, "approve", agree)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, n) == 1 })
	f.exec(t, `DELETE FROM outpost_agent_accounts WHERE owner_id = ?`, f.a.ID)
	f.answerPlan(t, n, "approve", "")
	eventually(t, 30*time.Second, "the item is ready", func() bool { return f.item(t, n).State == items.StateReady })
	f.ConnectAccount(t, f.a.Key, "claude-code", "api_key", "mine")
	branch := items.Branch(n)
	if msg := gitOut(t, f.repoW, "log", "-1", "--format=%s", branch); msg != "chore: activate package 02_greeting" {
		t.Fatalf("the head of %s is %q", branch, msg)
	}
	changed := gitOut(t, f.repoW, "diff-tree", "--no-commit-id", "--name-status", "-r", branch)
	for _, want := range []string{"M\t.specs/02_greeting/prd.md", "M\t.specs/02_greeting/requirements.json",
		"A\t.specs/02_greeting/spec.md", "A\t.specs/02_greeting/progress.json"} {
		if !strings.Contains(changed, want) {
			t.Errorf("the activation commit changes %q, want %q among them", changed, want)
		}
	}
	it := f.item(t, n)
	if it.Package == nil || it.Package.Status != "active" || it.Package.Head != f.repoW.Head(branch) {
		t.Fatalf("the item's package is %+v", it.Package)
	}
	if f.sessions(t, n, items.StepActivation) != 1 {
		t.Fatalf("%d activation sessions, want 1", f.sessions(t, n, items.StepActivation))
	}
	var activation string
	if err := f.DB().SqlDB.QueryRow(`SELECT container_id FROM outpost_item_sessions WHERE item_number = ? AND step = 'activation'`, n).
		Scan(&activation); err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, e := range f.execsOf(n) {
		if e.ContainerID == activation {
			cmds = append(cmds, strings.Join(e.Cmd, " "))
		}
	}
	version := slices.IndexFunc(cmds, func(c string) bool { return strings.Contains(c, "speca --version") })
	activate := slices.Index(cmds, "speca 02 --status active")
	if version < 0 || activate < version {
		t.Fatalf("the activation's execs are %q, want the spec check before speca 02 --status active", cmds)
	}
	for _, e := range f.execsOf(n) {
		if strings.Join(e.Cmd, " ") == "speca 02 --status active" && e.Workdir != "/outpost/repo" {
			t.Fatalf("the activation ran in %s", e.Workdir)
		}
	}
	found := false
	for _, ev := range f.itemEvents(t, f.a.ID, items.EventTypeState, n) {
		if ev["to"] == items.StateReady {
			found = true
		}
	}
	if !found {
		t.Fatal("no item.state event to ready")
	}
	// An activation run again after its push, as after a stop of the
	// server, finds the package active on the branch: the item is ready
	// again and the branch keeps its head.
	head := f.repoW.Head(branch)
	f.exec(t, `UPDATE outpost_items SET state = 'planning' WHERE number = ?`, n)
	if err := f.Items().StartSession(context.Background(), n, items.StepActivation); err != nil {
		t.Fatal(err)
	}
	if s := f.item(t, n).State; s != items.StateReady {
		t.Fatalf("after the activation ran again the item is %s (%q), want ready", s, f.failedDecisions(t, n, f.a.ID))
	}
	if got := f.repoW.Head(branch); got != head {
		t.Fatalf("the activation run again moved %s from %s to %s", branch, head, got)
	}

	// revise runs a revision with the comment as a person's finding.
	rev := f.reviewItem(t, "revise", agree, agree)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, rev) == 1 })
	f.answerPlan(t, rev, "revise", "split the API")
	eventually(t, 30*time.Second, "a second plan decision is open", func() bool { return len(f.planDecisions(t, rev)) == 2 && f.openPlans(t, rev) == 1 })
	if got := f.findingsFile(t, rev, 1); len(got) != 1 || got[0]["id"] != "P1" || got[0]["source"] != "person" || got[0]["text"] != "split the API" {
		t.Fatalf("the findings file is %v", got)
	}
	f.answerPlan(t, rev, "revise", "")
	eventually(t, 30*time.Second, "a third plan decision is open", func() bool { return len(f.planDecisions(t, rev)) == 3 && f.openPlans(t, rev) == 1 })
	if got := f.findingsFile(t, rev, 2); len(got) != 1 || got[0]["id"] != "P2" || got[0]["text"] != "The owner asked for a revision without a comment." {
		t.Fatalf("the findings file is %v", got)
	}

	// abandon abandons.
	gone := f.reviewItem(t, "abandon", agree)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, gone) == 1 })
	f.answerPlan(t, gone, "abandon", "")
	eventually(t, 5*time.Second, "the item is abandoned", func() bool { return f.item(t, gone).State == items.StateAbandoned })

	// A refused push fails the activation, and the item stays planning.
	refused := f.reviewItem(t, "refused", agree)
	eventually(t, 30*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, refused) == 1 })
	gitrepo.RefusePushes(f.repoW.Dir, true)
	f.answerPlan(t, refused, "approve", "")
	eventually(t, 30*time.Second, "the activation failed", func() bool { return len(f.failedDecisions(t, refused, f.a.ID)) > 0 })
	gitrepo.RefusePushes(f.repoW.Dir, false)
	if body := f.failedDecisions(t, refused, f.a.ID)[0]; !strings.HasPrefix(body, "activation failed: push failed: ") {
		t.Fatalf("the decision's body is %q", body)
	}
	if it := f.item(t, refused); it.State != items.StatePlanning || it.FailedStep != items.StepActivation {
		t.Fatalf("the item is %s with failed step %q", it.State, it.FailedStep)
	}

	// A person's revise starts a new run of at most 3 reviews.
	again := f.reviewItem(t, "again", object("A1"), object("A2"), object("A3"), object("A4"), agree)
	eventually(t, 60*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, again) == 1 })
	f.answerPlan(t, again, "revise", "try again")
	eventually(t, 60*time.Second, "a second plan decision is open", func() bool { return len(f.planDecisions(t, again)) == 2 && f.openPlans(t, again) == 1 })
	if r, v := f.sessions(t, again, items.StepRevision), f.sessions(t, again, items.StepReviewer); r != 4 || v != 5 {
		t.Fatalf("%d revisions and %d reviews, want 4 and 5", r, v)
	}
	if got := f.findingsFile(t, again, 3); len(got) != 1 || got[0]["id"] != "P3" {
		t.Fatalf("findings file 3 is %v, want the person's P3", got)
	}
	if got := f.findingsFile(t, again, 4); len(got) != 1 || got[0]["id"] != "R1-1" || got[0]["text"] != "A4" {
		t.Fatalf("findings file 4 is %v, want R1-1 of the new run", got)
	}
}

func TestPlan_NoApproval(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t)
	n := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "Auto", "text": "x", "plan": false,
		"plan_approval": false}).Number
	f.script(t, n, agenttest.ReviewFile, []agenttest.ReviewAnswer{agree})
	f.plan(t, f.a.Key, n)
	eventually(t, 30*time.Second, "the item is ready", func() bool { return f.item(t, n).State == items.StateReady })
	if msg := gitOut(t, f.repoW, "log", "-1", "--format=%s", items.Branch(n)); msg != "chore: activate package 02_greeting" {
		t.Fatalf("the head is %q", msg)
	}
	if d := f.planDecisions(t, n); len(d) != 0 {
		t.Fatalf("plan decisions %+v, want none", d)
	}

	stuck := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "Stuck", "text": "x", "plan": false,
		"plan_approval": false}).Number
	f.script(t, stuck, agenttest.ReviewFile, []agenttest.ReviewAnswer{object("x"), object("y"), object("z")})
	f.plan(t, f.a.Key, stuck)
	eventually(t, 60*time.Second, "the plan decision is open", func() bool { return f.openPlans(t, stuck) == 1 })
	if s := f.item(t, stuck).State; s != items.StatePlanning {
		t.Fatalf("the item is %s, want planning", s)
	}
}

func TestReview_FailedAskKeepsRound(t *testing.T) {
	t.Parallel()
	f := newPlanFixture(t, servertest.WithOptions(func(o *server.Options) { o.ItemTick = -1 }))
	ctx := context.Background()
	n := f.reviewItem(t, "kept", agree, agree)
	if err := f.Items().StartSession(ctx, n, items.StepPlanner); err != nil {
		t.Fatal(err)
	}
	branch := items.Branch(n)
	tasks := ".specs/02_greeting/tasks.json"
	good := gitOut(t, f.repoW, "show", branch+":"+tasks)
	f.repoW.Commit(t, branch, map[string]string{tasks: "not json"}, "break the tasks")
	if err := f.Items().StartSession(ctx, n, items.StepReviewer); err != nil {
		t.Fatal(err)
	}
	if d := f.failedDecisions(t, n, f.a.ID); len(d) != 1 {
		t.Fatalf("session_failed decisions %q, want the failed ask's", d)
	}
	f.repoW.Commit(t, branch, map[string]string{tasks: good}, "mend the tasks")
	if err := f.Items().StartSession(ctx, n, items.StepReviewer); err != nil {
		t.Fatal(err)
	}
	if f.openPlans(t, n) != 1 {
		t.Fatal("no plan decision after the review ran again")
	}
	if r := f.item(t, n).ReviewRound; r != 1 {
		t.Fatalf("the item's review round is %d, want 1: the failed ask used none", r)
	}
}
