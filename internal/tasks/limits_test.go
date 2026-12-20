package tasks_test

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// wantFailed waits until task n has failed and fails the test unless its
// failure is what match accepts, the transcript ends with a notice
// holding the failure, and nothing of the task runs any more. It answers
// the failure.
func (f *fixture) wantFailed(t *testing.T, n int64, what string, match func(string) bool) string {
	t.Helper()
	f.waitState(t, n, "failed")
	v := f.get(t, f.memberKey, n)
	if v.Failure == nil || !match(*v.Failure) {
		t.Fatalf("task %d's failure %v, want %s", n, v.Failure, what)
	}
	events := f.transcript(t, f.memberKey, n)
	if last := events[len(events)-1]; last.Kind != "notice" || last.Data["text"] != *v.Failure {
		t.Fatalf("task %d's transcript ends with %s %v, want a notice holding %q", n, last.Kind, last.Data, *v.Failure)
	}
	f.noContainerLeft(t, n)
	return *v.Failure
}

// retried retries task n, failing the test on anything but 202.
func (f *fixture) retried(t *testing.T, n int64) {
	t.Helper()
	if r := f.retry(t, n); r.Status != http.StatusAccepted {
		t.Fatalf("retrying task %d: status %d: %s", n, r.Status, r.Body)
	}
}

func TestStart_EngineFailure(t *testing.T) {
	t.Parallel()

	engineCases := []struct {
		name string
		fail func(*enginetest.Local)
		msg  string
	}{
		{"the image cannot be pulled", func(l *enginetest.Local) { l.FailPull("manifest unknown") }, "manifest unknown"},
		{"the container cannot start", func(l *enginetest.Local) { l.FailStart("no space left") }, "no space left"},
	}
	for _, tc := range engineCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.gitWorkspace(t, "web", scripts(appendTo("setup.log", "ran"), ""))
			tc.fail(f.eng)
			n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
			f.wantFailed(t, n, "the engine's message "+tc.msg, func(s string) bool { return s == tc.msg })
			if cs := f.containersOf(n); len(cs) != 0 {
				t.Fatalf("the engine holds %d containers of task %d, want none", len(cs), n)
			}

			f.eng.Clear()
			f.retried(t, n)
			f.waitState(t, n, "idle")
			if v := f.get(t, f.memberKey, n); v.Failure != nil {
				t.Fatalf("the retried task still shows the failure %q", *v.Failure)
			}
			if !hasAgentText(f.transcript(t, f.memberKey, n), "echo: hi") {
				t.Fatal("the retried task has not the agent's answer to its prompt")
			}
			if runs := f.scriptExecs(n, setupPath); len(runs) != 1 {
				t.Fatalf("setup ran %d times, want once", len(runs))
			}
			if got := lines(f.volumeFile(t, n, "home/setup.log")); !slices.Equal(got, []string{"ran"}) {
				t.Fatalf("setup.log %q, want one run", got)
			}

			r := f.retry(t, n)
			if r.Status != http.StatusConflict || r.ErrorMessage() != "task is not failed" {
				t.Fatalf("retrying an idle task: status %d %q, want 409 %q", r.Status, r.ErrorMessage(), "task is not failed")
			}
		})
	}

	t.Run("the clone or checkout fails", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		shim := f.shimGit(t)
		repo := f.gitWorkspace(t, "web", nil)
		repo.Commit(t, "outpost/1", map[string]string{"one.txt": "1"}, "Add one")

		// Task 1 starts from the branch it would create.
		one := f.create(t, f.memberKey, taskBody("web", "hi", map[string]any{"base_branch": "outpost/1"})).Number
		if one != 1 {
			t.Fatalf("the first task is numbered %d, want 1", one)
		}
		f.wantFailed(t, one, `"checkout: exit code 128" and git's last lines`, func(s string) bool {
			return strings.HasPrefix(s, "checkout: exit code 128\n") && strings.Contains(s, "already exists")
		})

		shim.fail(t, "clone", true)
		two := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
		f.wantFailed(t, two, `"clone: exit code 128" and git's last lines`, func(s string) bool {
			return s == "clone: exit code 128\nfatal: clone told to fail\nfatal: exiting with 128"
		})
		shim.fail(t, "clone", false)

		// A checkout that fails leaves the clone behind it; the retry
		// clones again into a clean directory.
		shim.fail(t, "checkout", true)
		f.retried(t, two)
		f.wantFailed(t, two, `"checkout: exit code 128"`, func(s string) bool {
			return strings.HasPrefix(s, "checkout: exit code 128\n")
		})
		stray := filepath.Join(f.eng.VolumeDir(containerName(two)), "repo.tmp", "stray.txt")
		if err := os.WriteFile(stray, []byte("left behind"), 0o644); err != nil {
			t.Fatalf("the failed checkout left no clone: %v", err)
		}
		shim.fail(t, "checkout", false)
		f.retried(t, two)
		f.waitState(t, two, "idle")
		if branch := f.git(t, two, "branch", "--show-current"); branch != "outpost/2" {
			t.Fatalf("task 2 is on %q, want outpost/2", branch)
		}
		if f.volumeFile(t, two, "repo/stray.txt") != "" {
			t.Fatal("the retried clone kept a file of the failed one")
		}
		if n := len(f.cloneExecs(two)); n != 3 {
			t.Fatalf("task 2 was cloned %d times, want 3", n)
		}
	})

	t.Run("the fork fails", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		shim := f.shimGit(t)
		p := fakeparley.New(t)
		f.parleyWorkspace(t, p, "web", nil)

		p.SetError(fakeparley.RouteForks, http.StatusInternalServerError, "the forge is down")
		n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
		f.wantFailed(t, n, `the prefix "fork: "`, func(s string) bool { return strings.HasPrefix(s, "fork: ") })
		p.SetError(fakeparley.RouteForks, 0, "")

		// The fork is made, then the checkout fails; the next retry
		// takes the same fork.
		shim.fail(t, "checkout", true)
		f.retried(t, n)
		f.wantFailed(t, n, `"checkout: exit code 128"`, func(s string) bool {
			return strings.HasPrefix(s, "checkout: exit code 128\n")
		})
		shim.fail(t, "checkout", false)
		f.retried(t, n)
		f.waitState(t, n, "idle")
		var made int
		for _, r := range p.RequestsTo(fakeparley.RouteForks) {
			if r.Status == http.StatusCreated {
				made++
			}
		}
		if made != 1 {
			t.Fatalf("the hub made %d forks, want one", made)
		}
		if branch := f.git(t, n, "branch", "--show-current"); branch != "outpost/1" {
			t.Fatalf("the task is on %q, want outpost/1", branch)
		}
	})

	t.Run("the agent exits without a result", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.gitWorkspace(t, "web", nil)
		n := f.create(t, f.memberKey, taskBody("web", "exit 3", nil)).Number
		f.waitState(t, n, "idle")
		notices := ofKind(f.transcript(t, f.memberKey, n), "notice")
		want := "the agent exited without a result: exit code 3\nfakeagent: told to exit\nfakeagent: exiting with 3"
		if len(notices) != 1 || notices[0].Data["text"] != want {
			t.Fatalf("notices %v, want one holding %q", notices, want)
		}

		f.sendMessage(t, n, "again", "")
		f.waitState(t, n, "idle")
		eventually(t, "the agent answered the next message", func() bool {
			return hasAgentText(f.transcript(t, f.memberKey, n), "echo: again")
		})
		runs := f.agentExecs(n)
		if len(runs) != 2 || !slices.Contains(runs[1].Cmd, "--resume") {
			t.Fatalf("the agent ran %d times, want twice, the second resuming: %v", len(runs), runs)
		}
	})
}

func TestAwakeLimit_QueuesInOrder(t *testing.T) {
	t.Parallel()

	t.Run("a limit of 2", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 2 }))
		f.gitWorkspace(t, "web", nil)
		bodies := make([]map[string]any, 4)
		for i := range bodies {
			bodies[i] = taskBody("web", "hi", nil)
		}
		statuses, views := f.createAll(t, 4, bodies)

		var awake, queued []int64
		for i, v := range views {
			if statuses[i] != http.StatusCreated {
				t.Fatalf("create %d: status %d", i+1, statuses[i])
			}
			if v.State == "queued" {
				queued = append(queued, v.Number)
			} else {
				awake = append(awake, v.Number)
			}
		}
		slices.Sort(awake)
		slices.Sort(queued)
		if !slices.Equal(awake, []int64{1, 2}) || !slices.Equal(queued, []int64{3, 4}) {
			t.Fatalf("tasks %v answered awake and %v queued, want 1 and 2 awake, 3 and 4 queued", awake, queued)
		}
		for _, n := range awake {
			f.waitState(t, n, "idle")
			if cs := f.containersOf(n); len(cs) != 1 || !cs[0].Running {
				t.Fatalf("task %d has containers %+v, want one running", n, cs)
			}
		}
		stillQueued := func(n int64) {
			t.Helper()
			if s := f.stored(t, n, "state"); s != "queued" {
				t.Fatalf("task %d is %s, want queued", n, s)
			}
			if cs := f.containersOf(n); len(cs) != 0 {
				t.Fatalf("queued task %d has containers %+v", n, cs)
			}
		}
		stillQueued(3)
		stillQueued(4)

		f.archived(t, 2)
		f.waitState(t, 3, "idle")
		stillQueued(4)
		f.archived(t, 1)
		f.waitState(t, 4, "idle")
	})

	t.Run("40 by default", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.gitWorkspace(t, "web", nil)
		if got := f.s.Tasks().Options().MaxAwake; got != 40 {
			t.Fatalf("the awake limit is %d, want 40", got)
		}
		bodies := make([]map[string]any, 41)
		for i := range bodies {
			bodies[i] = taskBody("web", "hi", nil)
		}
		statuses, views := f.createAll(t, 8, bodies)
		var queued []int64
		for i, v := range views {
			if statuses[i] != http.StatusCreated {
				t.Fatalf("create %d: status %d", i+1, statuses[i])
			}
			if v.State == "queued" {
				queued = append(queued, v.Number)
			}
		}
		if !slices.Equal(queued, []int64{41}) {
			t.Fatalf("tasks %v answered queued, want only the 41st", queued)
		}
		f.waitState(t, 40, "idle")
		if s := f.stored(t, 41, "state"); s != "queued" {
			t.Fatalf("the 41st task is %s, want queued", s)
		}
	})
}
