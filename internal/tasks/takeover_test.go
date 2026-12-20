package tasks_test

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/guard"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// takenOver is the answer of a takeover.
type takenOver struct {
	Branch string `json:"branch"`
	Remote string `json:"remote"`
	Head   string `json:"head"`
}

// takeover takes task n over through the key, failing the test on
// anything but 200.
func (s *shared) takeover(t *testing.T, key string, n int64) takenOver {
	t.Helper()
	r := s.Do(t, http.MethodPost, taskPath(n, "takeover"), key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("taking task %d over: status %d: %s", n, r.Status, r.Body)
	}
	var v takenOver
	r.JSON(t, &v)
	return v
}

// git runs git in dir and answers its output, trimmed, failing the test
// when it fails.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repoDir is the repository in task n's volume.
func (s *shared) repoDir(n int64) string {
	return filepath.Join(s.Local.VolumeDir(tasks.ContainerName(n)), "repo")
}

// running is the number of task n's containers that run, the
// short-lived ones of its takeovers included.
func (s *shared) running(n int64) int {
	count := 0
	for _, c := range s.Local.Containers() {
		if strings.HasPrefix(c.Name, tasks.ContainerName(n)) && c.Running {
			count++
		}
	}
	return count
}

// heldView is a task as the API answers it, with its status for the
// caller and its holder.
type heldView struct {
	view
	Status string  `json:"status"`
	HeldBy *string `json:"held_by"`
}

// taskView reads task n through the key.
func (s *shared) taskView(t *testing.T, key string, n int64) heldView {
	t.Helper()
	r := s.Do(t, http.MethodGet, taskPath(n), key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("reading task %d: status %d: %s", n, r.Status, r.Body)
	}
	var v heldView
	r.JSON(t, &v)
	return v
}

// remoteURL is the URL the workspace's repository is served at.
func (s *shared) remoteURL(t *testing.T) string {
	t.Helper()
	var url string
	if err := s.DB().SqlDB.QueryRow(`SELECT repo FROM outpost_workspaces WHERE name = ?`, s.Workspace).Scan(&url); err != nil {
		t.Fatal(err)
	}
	return url
}

// dirty is a prompt that leaves b.go changed and c.go untracked.
const dirty = "tool printf 'one\\nTWO\\n' > b.go && echo c > c.go"

// newTakeoverTask commits b.go to main and creates a task of A whose agent
// ran the prompt, idle, with B its Driver.
func (s *shared) newTakeoverTask(t *testing.T, prompt string, extra ...func(map[string]any)) int64 {
	t.Helper()
	if !slices.Contains(strings.Split(git(t, s.Repo.Dir, "ls-tree", "--name-only", "main"), "\n"), "b.go") {
		s.Repo.Commit(t, "main", map[string]string{"b.go": "one\ntwo\n"}, "Add b.go")
	}
	body := map[string]any{"workspace": s.Workspace, "agent": "claude-code", "model": "sonnet", "prompt": prompt}
	for _, e := range extra {
		e(body)
	}
	r := s.Do(t, http.MethodPost, "/api/v1/tasks", s.A.Key, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: status %d: %s", r.Status, r.Body)
	}
	var v view
	r.JSON(t, &v)
	s.WaitState(t, v.Number, "idle")
	s.grant(t, v.Number, s.B.ID, "driver")
	return v.Number
}

func TestTakeover(t *testing.T) {
	t.Parallel()
	s := newSleepyShared(t, servertest.WithOptions(func(o *server.Options) { o.PreviewWait = time.Second }))

	t.Run("a clean tree pushes the agent's commit", func(t *testing.T) {
		m := s.newTakeoverTask(t, "tool echo x > x.go && git add x.go && "+
			"GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.com GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@example.com git commit -q -m agent")
		head := git(t, s.repoDir(m), "rev-parse", "HEAD")
		got := s.takeover(t, s.A.Key, m)
		if got.Head != head || s.Repo.Head(got.Branch) != head {
			t.Fatalf("a clean takeover's head is %s and the remote's %s, want the agent's %s", got.Head, s.Repo.Head(got.Branch), head)
		}
	})

	t.Run("a plain push a moved branch refuses", func(t *testing.T) {
		m := s.newTakeoverTask(t, dirty)
		branch := s.taskView(t, s.A.Key, m).Branch
		moved := s.Repo.Commit(t, branch, map[string]string{"other.go": "o\n"}, "Elsewhere")
		head, status := git(t, s.repoDir(m), "rev-parse", "HEAD"), git(t, s.repoDir(m), "status", "--porcelain")
		r := s.Do(t, http.MethodPost, taskPath(m, "takeover"), s.A.Key, nil)
		if r.Status != http.StatusBadGateway || !strings.HasPrefix(r.ErrorMessage(), "push failed: ") || len(r.ErrorMessage()) == len("push failed: ") {
			t.Fatalf("a takeover onto a moved branch: status %d: %s", r.Status, r.Body)
		}
		if s.Repo.Head(branch) != moved || git(t, s.repoDir(m), "rev-parse", "HEAD") != head ||
			git(t, s.repoDir(m), "status", "--porcelain") != status || s.State(t, m) != "idle" {
			t.Fatalf("a refused push changed the branch, the repository or the task (%s)", s.State(t, m))
		}
	})

	t.Run("an asleep task in auto mode, its token revoked", func(t *testing.T) {
		m := s.newTakeoverTask(t, dirty, func(b map[string]any) { b["mode"] = "auto" })
		if _, err := os.Stat(filepath.Join(s.Local.VolumeDir(tasks.ContainerName(m)), strings.TrimPrefix(guard.HooksPath, tasks.VolumeMount+"/"), "pre-push")); err != nil {
			t.Fatalf("the guard's pre-push hook: %v", err)
		}
		s.putToSleep(t, m)
		before := len(s.Local.Containers())
		got := s.takeover(t, s.A.Key, m)
		if s.Repo.Head(got.Branch) != got.Head {
			t.Fatalf("the asleep task's takeover did not push")
		}
		if after := len(s.Local.Containers()); after != before+1 || s.running(m) != 0 {
			t.Fatalf("the takeover of an asleep task made %d containers, %d still running; want one, removed", after-before, s.running(m))
		}
	})
	// A service on port 3000, for a preview of the held task.
	s.Repo.Commit(t, "main", map[string]string{servicesPath: "services:\n  - name: web\n    command: sleep 600\n    port: 3000\n"}, "Declare a service")
	n := s.newTakeoverTask(t, dirty)
	tok := s.sessionToken(t, n)
	branch := s.taskView(t, s.A.Key, n).Branch

	got := s.takeover(t, s.B.Key, n)
	if got.Branch != branch || got.Remote != s.remoteURL(t) || got.Head == "" {
		t.Fatalf("the takeover answered %+v, want branch %s on %s", got, branch, s.remoteURL(t))
	}
	if head := s.Repo.Head(branch); head != got.Head {
		t.Fatalf("the remote's %s is at %s, want the takeover's head %s", branch, head, got.Head)
	}
	var email string
	if err := s.DB().SqlDB.QueryRow(`SELECT email FROM users WHERE id = ?`, s.B.ID).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if meta := git(t, s.Repo.Dir, "log", "-1", "--format=%s|%an|%ae|%cn|%ce", got.Head); meta != "wip: taken over by b|b|"+email+"|b|"+email {
		t.Fatalf("the wip commit is %q, want b's 'wip: taken over by b'", meta)
	}
	if b, c := git(t, s.Repo.Dir, "show", got.Head+":b.go"), git(t, s.Repo.Dir, "show", got.Head+":c.go"); b != "one\nTWO" || c != "c" {
		t.Fatalf("the wip commit holds b.go %q and c.go %q", b, c)
	}
	v := s.taskView(t, s.A.Key, n)
	if v.State != "held" || v.HeldBy == nil || *v.HeldBy != s.B.ID {
		t.Fatalf("the task is %s held by %v, want held by b", v.State, v.HeldBy)
	}
	if v.Status != "Waiting on b" {
		t.Fatalf("a's status is %q, want Waiting on b", v.Status)
	}
	if st := s.taskView(t, s.B.Key, n).Status; st != "Needs you" {
		t.Fatalf("b's status is %q, want Needs you", st)
	}
	if got := s.running(n); got != 0 {
		t.Fatalf("%d containers run for the held task", got)
	}
	if r := s.Do(t, http.MethodGet, taskPath(n), tok, nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("the session token after the takeover: status %d", r.Status)
	}
	id, _ := s.SendMessage(t, s.A.Key, n, "meanwhile", "")
	time.Sleep(300 * time.Millisecond)
	if st := s.messageState(t, id); st != "queued" || s.State(t, n) != "held" {
		t.Fatalf("a message to the held task is %s with the task %s, want queued and held", st, s.State(t, n))
	}

	// While held, a check-in falling due and a preview do not wake it.
	if r := s.Do(t, http.MethodPost, taskPath(n, "checkins"), s.A.Key, map[string]any{"in_minutes": 1, "note": "look again"}); r.Status != http.StatusCreated {
		t.Fatalf("scheduling a check-in: status %d: %s", r.Status, r.Body)
	}
	s.clock.Advance(2 * time.Minute)
	if err := s.Tasks().RunCheckins(tasks.WithRunner(context.Background(), s.Tasks())); err != nil {
		t.Fatal(err)
	}
	var checkinState string
	if err := s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_messages WHERE source = 'checkin'`).Scan(&checkinState); err != nil || checkinState != "queued" {
		t.Fatalf("the check-in's message: %v %q, want queued", err, checkinState)
	}
	r := s.Do(t, http.MethodPost, taskPath(n, "previews"), s.A.Key, map[string]any{"port": 3000})
	var p struct {
		URL string `json:"url"`
	}
	r.JSON(t, &p)
	if r.Status != http.StatusCreated {
		t.Fatalf("opening a preview: status %d: %s", r.Status, r.Body)
	}
	if resp, err := http.Get(s.URL + p.URL); err == nil {
		resp.Body.Close()
	}
	if st := s.State(t, n); st != "held" || s.running(n) != 0 {
		t.Fatalf("after a check-in and a preview the task is %s with %d containers, want held with none", st, s.running(n))
	}

}

func TestResume(t *testing.T) {
	t.Parallel()
	s := newSleepyShared(t)
	n := s.newTakeoverTask(t, dirty)
	got := s.takeover(t, s.B.Key, n)
	s.SendMessage(t, s.A.Key, n, "while held", "")
	s.note(t, s.A.Key, n, "after the resume")
	h2 := s.Repo.Commit(t, got.Branch, map[string]string{"h2.go": "by hand\n"}, "By hand")

	r := s.Do(t, http.MethodPost, taskPath(n, "resume"), s.A.Key, nil)
	var v view
	r.JSON(t, &v)
	if r.Status != http.StatusAccepted || v.Number != n {
		t.Fatalf("resuming: status %d: %s", r.Status, r.Body)
	}
	s.waitEcho(t, n, "while held")
	dir := s.repoDir(n)
	if head := git(t, dir, "rev-parse", "HEAD"); head != h2 {
		t.Fatalf("the resumed repository is at %s, want %s", head, h2)
	}
	if st := git(t, dir, "status", "--porcelain"); st != "" {
		t.Fatalf("the resumed repository is not clean:\n%s", st)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "h2.go")); err != nil || string(b) != "by hand\n" {
		t.Fatalf("h2.go in the working tree: %v %q", err, b)
	}
	resumed := after(t, s.transcriptOf(t, n), "resumed by a at "+h2[:7])
	if texts := userTexts(resumed); !slices.Equal(texts, []string{notesHeader + "\n- a: after the resume", "while held"}) {
		t.Fatalf("the turns after the resume are %q, want the notes and then the queued message", texts)
	}
	if v := s.taskView(t, s.A.Key, n); v.State != "idle" || v.HeldBy != nil {
		t.Fatalf("the resumed task is %s held by %v, want idle and not held", v.State, v.HeldBy)
	}
}

func TestTakeover_Rejects(t *testing.T) {
	t.Parallel()
	s := newSleepyShared(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 2 }))
	n := s.newTakeoverTask(t, dirty)
	s.grant(t, n, s.C.ID, "watcher")
	if r := s.Do(t, http.MethodPost, taskPath(n, "takeover"), s.C.Key, nil); r.Status != http.StatusForbidden || r.ErrorMessage() != "only a driver can do this" {
		t.Fatalf("a takeover by a Watcher: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, taskPath(n, "resume"), s.A.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "task is not held" {
		t.Fatalf("resuming a task that is not held: status %d: %s", r.Status, r.Body)
	}

	// A push the remote refuses changes nothing.
	gitrepo.RefusePushes(s.Repo.Dir, true)
	dir := s.repoDir(n)
	head, status, running := git(t, dir, "rev-parse", "HEAD"), git(t, dir, "status", "--porcelain"), s.running(n)
	r := s.Do(t, http.MethodPost, taskPath(n, "takeover"), s.B.Key, nil)
	if r.Status != http.StatusBadGateway || !strings.HasPrefix(r.ErrorMessage(), "push failed: ") {
		t.Fatalf("a takeover whose push is refused: status %d: %s", r.Status, r.Body)
	}
	if git(t, dir, "rev-parse", "HEAD") != head || git(t, dir, "status", "--porcelain") != status || status != "M b.go\n?? c.go" ||
		s.State(t, n) != "idle" || s.running(n) != running {
		t.Fatalf("a refused push changed the task: %s, HEAD %s, status %q", s.State(t, n), git(t, dir, "rev-parse", "HEAD"), git(t, dir, "status", "--porcelain"))
	}
	gitrepo.RefusePushes(s.Repo.Dir, false)

	// A takeover while a turn runs is refused and the turn goes on.
	s.SendMessage(t, s.A.Key, n, "sleep 2", "")
	s.WaitState(t, n, "working")
	if r := s.Do(t, http.MethodPost, taskPath(n, "takeover"), s.B.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "a turn is running; stop it first" {
		t.Fatalf("a takeover while a turn runs: status %d: %s", r.Status, r.Body)
	}
	s.waitEcho(t, n, "sleep 2")

	s.takeover(t, s.B.Key, n)
	if r := s.Do(t, http.MethodPost, taskPath(n, "takeover"), s.A.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "task is held by b" {
		t.Fatalf("a takeover of a held task: status %d: %s", r.Status, r.Body)
	}

	// A task queued behind the awake limit has no repository yet.
	s.CreateTask(t, s.A.Key, "say 1")
	queued := s.CreateTask(t, s.A.Key, "say 2")
	if st := s.State(t, queued); st != "queued" {
		t.Fatalf("the last task is %s, want queued", st)
	}
	if r := s.Do(t, http.MethodPost, taskPath(queued, "takeover"), s.A.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "task has no repository yet" {
		t.Fatalf("a takeover of a task that never cloned: status %d: %s", r.Status, r.Body)
	}

	if r := s.Do(t, http.MethodPost, taskPath(s.n, "archive"), s.A.Key, nil); r.Status >= 300 {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, taskPath(s.n, "takeover"), s.A.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "task is archived" {
		t.Fatalf("a takeover of an archived task: status %d: %s", r.Status, r.Body)
	}
}
