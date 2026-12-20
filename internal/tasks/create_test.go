package tasks_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

func TestCreateTask_AnswersTheTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	api := f.gitWorkspace(t, "api", nil)
	release := api.Commit(t, "release", map[string]string{"RELEASE.md": "1.0\n"}, "Cut the release")

	long := strings.Repeat("x", 250)
	cases := []struct {
		workspace string
		body      map[string]any
		title     string
	}{
		{"web", taskBody("web", "\n\n  Fix login\nmore", nil), "Fix login"},
		{"api", taskBody("api", long+"\nsecond line", nil), long[:200]},
		{"web", taskBody("web", "anything", map[string]any{"title": "Mine"}), "Mine"},
	}
	var views []view
	for i, tc := range cases {
		r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey, tc.body)
		if r.Status != http.StatusCreated {
			t.Fatalf("case %d: status %d, want 201: %s", i, r.Status, r.Body)
		}
		var raw map[string]any
		r.JSON(t, &raw)
		for _, field := range []string{"number", "title", "workspace", "base_branch", "branch", "agent", "model",
			"owner", "state", "failure", "scripts", "created_at", "archived_at", "files_deleted_at"} {
			if _, ok := raw[field]; !ok {
				t.Fatalf("case %d: the view lacks %s: %s", i, field, r.Body)
			}
		}
		var v view
		r.JSON(t, &v)
		if v.Title != tc.title {
			t.Errorf("case %d: title %q, want %q", i, v.Title, tc.title)
		}
		if v.Number != int64(i+1) {
			t.Errorf("case %d: number %d, want %d", i, v.Number, i+1)
		}
		if v.Branch != fmt.Sprintf("outpost/%d", v.Number) || v.BaseBranch != "main" {
			t.Errorf("case %d: branch %q from %q, want outpost/%d from main", i, v.Branch, v.BaseBranch, v.Number)
		}
		if v.Workspace.Name != tc.workspace || v.Workspace.ID == "" {
			t.Errorf("case %d: workspace %+v, want %s with its id", i, v.Workspace, tc.workspace)
		}
		if v.Agent != "claude-code" || v.Model != "sonnet" || v.Owner != f.memberID {
			t.Errorf("case %d: agent %q, model %q, owner %q", i, v.Agent, v.Model, v.Owner)
		}
		if v.State != "starting" {
			t.Errorf("case %d: state %q, want starting", i, v.State)
		}
		if !servertest.MillisUTC.MatchString(v.CreatedAt) || v.ArchivedAt != nil || v.FilesDeletedAt != nil || v.Failure != nil {
			t.Errorf("case %d: created_at %q, archived_at %v, files_deleted_at %v, failure %v", i, v.CreatedAt, v.ArchivedAt, v.FilesDeletedAt, v.Failure)
		}
		views = append(views, v)
	}
	for _, v := range views {
		f.waitState(t, v.Number, "idle")
	}

	r := f.s.Do(t, http.MethodGet, "/api/v1/tasks", f.memberKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /tasks: status %d: %s", r.Status, r.Body)
	}
	var list struct {
		Tasks []view `json:"tasks"`
	}
	r.JSON(t, &list)
	var numbers []int64
	for _, v := range list.Tasks {
		numbers = append(numbers, v.Number)
	}
	if !slices.Equal(numbers, []int64{3, 2, 1}) {
		t.Fatalf("GET /tasks numbers %v, want [3 2 1]", numbers)
	}
	second := f.get(t, f.memberKey, 2)
	want := views[1]
	want.State, want.Scripts = second.State, second.Scripts
	if fmt.Sprint(second) != fmt.Sprint(want) {
		t.Fatalf("GET /tasks/2 = %+v, want %+v", second, want)
	}

	rel := f.create(t, f.memberKey, taskBody("api", "on release", map[string]any{"base_branch": "release"}))
	if rel.BaseBranch != "release" {
		t.Fatalf("base_branch %q, want release", rel.BaseBranch)
	}
	f.waitState(t, rel.Number, "idle")
	if head := f.git(t, rel.Number, "rev-parse", "HEAD"); head != release {
		t.Fatalf("the repository is at %s, want release's head %s", head, release)
	}
}

func TestCreateTask_RejectsBadFields(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	p := fakeparley.New(t)
	f.parleyWorkspace(t, p, "far", nil)
	p.Stop()

	volumes, containers := len(f.eng.Volumes()), len(f.eng.Containers())
	cases := []struct {
		name    string
		body    map[string]any
		status  int
		message string
	}{
		{"agent", taskBody("web", "hi", map[string]any{"agent": "gpt"}), 400, "agent must be claude-code or codex"},
		{"empty model", taskBody("web", "hi", map[string]any{"model": ""}), 400, "model must be 1 to 128 characters"},
		{"long model", taskBody("web", "hi", map[string]any{"model": strings.Repeat("m", 129)}), 400, "model must be 1 to 128 characters"},
		{"empty prompt", taskBody("web", "", nil), 400, "prompt must be 1 to 100000 bytes"},
		{"long prompt", taskBody("web", strings.Repeat("p", 100001), nil), 400, "prompt must be 1 to 100000 bytes"},
		{"empty title", taskBody("web", "hi", map[string]any{"title": ""}), 400, "title must be 1 to 200 characters"},
		{"long title", taskBody("web", "hi", map[string]any{"title": strings.Repeat("t", 201)}), 400, "title must be 1 to 200 characters"},
		{"long title of é", taskBody("web", "hi", map[string]any{"title": strings.Repeat("é", 201)}), 400, "title must be 1 to 200 characters"},
		{"workspace", taskBody("nope", "hi", nil), 404, "workspace not found"},
		{"base branch", taskBody("web", "hi", map[string]any{"base_branch": "no-such"}), 400, "base branch no-such not found"},
	}
	for _, tc := range cases {
		r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey, tc.body)
		if r.Status != tc.status || r.ErrorMessage() != tc.message {
			t.Errorf("%s: got %d %q, want %d %q", tc.name, r.Status, r.ErrorMessage(), tc.status, tc.message)
		}
	}
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey, taskBody("far", "hi", nil))
	if prefix := "hub " + p.URL() + " unreachable: "; r.Status != http.StatusServiceUnavailable || !strings.HasPrefix(r.ErrorMessage(), prefix) {
		t.Errorf("a stopped hub: got %d %q, want 503 with the prefix %q", r.Status, r.ErrorMessage(), prefix)
	}
	r = f.s.DoRaw(t, http.MethodPost, "/api/v1/tasks", f.memberKey, []byte(`not json`))
	if r.Status != http.StatusBadRequest || r.ErrorMessage() != "body must be a JSON object" {
		t.Errorf("a body that is not JSON: got %d %q", r.Status, r.ErrorMessage())
	}
	if n := f.countTasks(t); n != 0 {
		t.Fatalf("%d tasks stored after refusals, want none", n)
	}
	if len(f.eng.Volumes()) != volumes || len(f.eng.Containers()) != containers {
		t.Fatalf("the refusals made volumes %v or containers %v", f.eng.Volumes(), f.eng.Containers())
	}

	passing := []struct {
		name string
		body map[string]any
	}{
		{"model of 128", taskBody("web", "hi", map[string]any{"model": strings.Repeat("m", 128)})},
		{"title of 200", taskBody("web", "hi", map[string]any{"title": strings.Repeat("t", 200)})},
		{"title of 200 é", taskBody("web", "hi", map[string]any{"title": strings.Repeat("é", 200)})},
		{"model of 128 é", taskBody("web", "hi", map[string]any{"model": strings.Repeat("é", 128)})},
		{"prompt of 100000 bytes", taskBody("web", strings.Repeat("p", 100000), nil)},
	}
	var created []int64
	for _, tc := range passing {
		r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey, tc.body)
		if r.Status != http.StatusCreated {
			t.Errorf("%s: status %d, want 201: %s", tc.name, r.Status, r.Body)
			continue
		}
		var v view
		r.JSON(t, &v)
		created = append(created, v.Number)
	}
	for _, n := range created {
		f.waitState(t, n, "idle")
	}
}

func TestCreateTask_NeedsAnAccount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)

	volumes, containers, execs := len(f.eng.Volumes()), len(f.eng.Containers()), len(f.eng.Execs())
	body := taskBody("web", "hi", map[string]any{"agent": "codex", "model": "gpt-5"})
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", f.memberKey, body)
	if r.Status != http.StatusConflict || r.ErrorMessage() != "connect an account for codex" {
		t.Fatalf("got %d %q, want 409 \"connect an account for codex\"", r.Status, r.ErrorMessage())
	}
	if n := f.countTasks(t); n != 0 {
		t.Fatalf("%d tasks stored, want none", n)
	}
	if len(f.eng.Volumes()) != volumes || len(f.eng.Containers()) != containers || len(f.eng.Execs()) != execs {
		t.Fatal("the refused task called the engine")
	}

	f.s.AddTeamKey(t, f.adminKey, "codex", "shared")
	v := f.create(t, f.memberKey, body)
	f.waitState(t, v.Number, "idle")
}

func TestCreateTask_AnswersTheAdmittedState(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	// Each start fails at once, often before the answer is written.
	f.eng.FailStart("no room for the container")
	for i := range 10 {
		v := f.create(t, f.memberKey, taskBody("web", "hi", nil))
		if v.State != "starting" {
			t.Fatalf("task %d of 10 was answered %s, want starting, the state its admission gave it", i+1, v.State)
		}
	}
}
