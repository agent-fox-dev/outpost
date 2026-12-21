package guard_test

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// hookRun is how a pre-push hook run ended.
type hookRun struct {
	code   int
	stderr string
}

// prePush runs task n's installed pre-push hook as git runs it, in its
// repository with its home, git's arguments and the ref lines on stdin,
// and answers how it ended once it does.
func (g *guarded) prePush(t *testing.T, n int64, stdin string) <-chan hookRun {
	t.Helper()
	vol := g.Local.VolumeDir(tasks.ContainerName(n))
	cmd := exec.Command(filepath.Join(vol, "home", ".outpost", "hooks", "pre-push"), "origin", g.remoteURL(t, n))
	cmd.Dir = filepath.Join(vol, "repo")
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(vol, "home"))
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	done := make(chan hookRun, 1)
	if err := cmd.Start(); err != nil {
		t.Fatalf("running the pre-push hook: %v", err)
	}
	go func() {
		err := cmd.Wait()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			code = -1
		}
		done <- hookRun{code: code, stderr: stderr.String()}
	}()
	return done
}

// remoteURL is the URL of task n's origin.
func (g *guarded) remoteURL(t *testing.T, n int64) string {
	t.Helper()
	out, err := exec.Command("git", "-C", filepath.Join(g.Local.VolumeDir(tasks.ContainerName(n)), "repo"), "remote", "get-url", "origin").Output()
	if err != nil {
		t.Fatalf("reading origin's URL: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// hookEnded waits for a hook run.
func hookEnded(t *testing.T, run <-chan hookRun, within time.Duration) hookRun {
	t.Helper()
	select {
	case r := <-run:
		return r
	case <-time.After(within):
		t.Fatalf("the pre-push hook did not end within %v", within)
		return hookRun{}
	}
}

// heldPush waits for task n's undecided push action with the summary, and
// answers its id.
func (g *guarded) heldPush(t *testing.T, n int64, summary string) string {
	t.Helper()
	var id string
	eventually(t, "the push action "+summary, func() bool {
		err := g.DB().SqlDB.QueryRow(`SELECT id FROM outpost_guard_actions WHERE task_number = ? AND kind = 'push' AND summary = ?
			AND state = 'asked'`, n, summary).Scan(&id)
		return err == nil
	})
	return id
}

func TestPrePush(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	n, _ := g.task(t, nil)
	g.setReviewer(t, n, "refuse")
	g.identify(t, n)
	vol := g.Local.VolumeDir(tasks.ContainerName(n))
	repo, home := filepath.Join(vol, "repo"), filepath.Join(vol, "home")
	before := g.Repo.Head("main")

	// A script's push is no push to the hook rules; its pre-push hook asks.
	if err := os.WriteFile(filepath.Join(repo, "push.sh"), []byte(commit+" && git push origin HEAD:main\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mark := len(g.guardEvents(t, n))
	g.send(t, n, bashCall("sh push.sh"))
	held := g.eventFrom(t, n, mark, map[string]any{"kind": "push", "state": "held", "summary": "push HEAD to refs/heads/main on origin"})
	g.eventWith(t, n, map[string]any{"id": held["id"], "state": "asked"})
	for _, ev := range g.guardEvents(t, n)[mark:] {
		if ev["summary"] == "sh push.sh" {
			t.Fatalf("the hook rules held the script: %v", ev)
		}
	}
	req, _ := g.requestOf(t, n, held["id"].(string))
	g.answer(t, req, "no")
	g.WaitState(t, n, "idle")
	if results := g.toolResults(t, n); !slices.ContainsFunc(results, func(r string) bool { return strings.Contains(r, "outpost: push to main refused") }) {
		t.Fatalf("the refused push's output %q, want \"outpost: push to main refused\"", results)
	}
	if g.Repo.Head("main") != before {
		t.Fatal("the refused push changed the remote's main")
	}

	sha := func() string {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}()
	zero := strings.Repeat("0", 40)
	own := "refs/heads/outpost/1 " + sha + " refs/heads/outpost/1 " + zero + "\n"

	// The session's branch to origin passes at once.
	if r := hookEnded(t, g.prePush(t, n, own), 5*time.Second); r.code != 0 {
		t.Fatalf("pushing outpost/1: exit %d %s", r.code, r.stderr)
	}

	// Two refs, one of them risky: one push action naming that ref.
	two := own + "refs/heads/x " + sha + " refs/heads/main " + before + "\n"
	run := g.prePush(t, n, two)
	id := g.heldPush(t, n, "push refs/heads/x to refs/heads/main on origin")
	req, _ = g.requestOf(t, n, id)
	g.answer(t, req, "no")
	if r := hookEnded(t, run, 10*time.Second); r.code != 1 || !strings.Contains(r.stderr, "outpost: push to main refused") {
		t.Fatalf("the refused push: exit %d %q, want 1 with \"outpost: push to main refused\"", r.code, r.stderr)
	}

	// The repository's previous pre-push hook runs after an allowed push,
	// with git's arguments and the ref lines, and its status is the hook's.
	prev := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/prev-args\"\ncat > \"$HOME/prev-stdin\"\nexit 1\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "pre-push"), []byte(prev), 0o755); err != nil {
		t.Fatal(err)
	}
	if r := hookEnded(t, g.prePush(t, n, own), 5*time.Second); r.code != 1 {
		t.Fatalf("an allowed push with a failing previous hook: exit %d %s, want 1", r.code, r.stderr)
	}
	args, _ := os.ReadFile(filepath.Join(home, "prev-args"))
	stdin, _ := os.ReadFile(filepath.Join(home, "prev-stdin"))
	if want := "origin\n" + g.remoteURL(t, n) + "\n"; string(args) != want || string(stdin) != own {
		t.Fatalf("the previous hook got the arguments %q and stdin %q, want %q and %q", args, stdin, want, own)
	}
	_ = os.Remove(filepath.Join(home, "prev-args"))
	run = g.prePush(t, n, two)
	id = g.heldPush(t, n, "push refs/heads/x to refs/heads/main on origin")
	req, _ = g.requestOf(t, n, id)
	g.answer(t, req, "no")
	if r := hookEnded(t, run, 10*time.Second); r.code != 1 {
		t.Fatalf("the refused push: exit %d %s, want 1", r.code, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(home, "prev-args")); err == nil {
		t.Fatal("the previous hook ran after a refused push")
	}
	if err := os.Remove(filepath.Join(repo, ".git", "hooks", "pre-push")); err != nil {
		t.Fatal(err)
	}

	// In full every push passes, from the turn the mode applies to.
	if r := g.Do(t, http.MethodPatch, "/api/v1/tasks/"+itoa(n), g.A.Key, map[string]any{"mode": "full"}); r.Status != http.StatusOK {
		t.Fatalf("setting mode full: status %d %s", r.Status, r.Body)
	}
	g.send(t, n, bashCall(commit+" && git push origin HEAD:main"))
	eventually(t, "the push in full", func() bool { return g.Repo.Head("main") != before })
	g.WaitState(t, n, "idle")
	if r := hookEnded(t, g.prePush(t, n, two), 5*time.Second); r.code != 0 {
		t.Fatalf("a push in full: exit %d %s", r.code, r.stderr)
	}
}

// An allowed git push of the turn lets the pre-push check through only for
// the refs it named: a push of another ref is held and asked.
func TestPrePush_AllowedPushCoversOnlyItsRefs(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	n, tok := g.task(t, nil)
	g.setReviewer(t, n, "refuse")
	// The push is allowed in the turn the pre-push checks run in.
	g.WaitState(t, n, "idle")
	r := g.ask(t, n, tok, "Bash", map[string]any{"command": "git push origin HEAD:main"})
	if r.Status != http.StatusCreated {
		t.Fatalf("asking about the git push: status %d %s", r.Status, r.Body)
	}
	var v struct {
		ID string `json:"id"`
	}
	r.JSON(t, &v)
	g.eventWith(t, n, map[string]any{"id": v.ID, "state": "asked"})
	req, _ := g.requestOf(t, n, v.ID)
	g.answer(t, req, "yes")
	eventually(t, "the git push allowed", func() bool {
		var state string
		_ = g.DB().SqlDB.QueryRow(`SELECT state FROM outpost_guard_actions WHERE id = ?`, v.ID).Scan(&state)
		return state == "allowed"
	})

	sha, before, zero := strings.Repeat("a", 40), g.Repo.Head("main"), strings.Repeat("0", 40)
	other := "refs/heads/x " + sha + " refs/heads/release " + zero + "\n"
	run := g.prePush(t, n, other)
	id := g.heldPush(t, n, "push refs/heads/x to refs/heads/release on origin")
	req, _ = g.requestOf(t, n, id)
	g.answer(t, req, "no")
	if r := hookEnded(t, run, 10*time.Second); r.code != 1 {
		t.Fatalf("a push of another ref than the allowed one: exit %d %s, want 1", r.code, r.stderr)
	}

	// The ref the allowed push named passes at once.
	named := "HEAD " + sha + " refs/heads/main " + before + "\n"
	if r := hookEnded(t, g.prePush(t, n, named), 5*time.Second); r.code != 0 {
		t.Fatalf("the allowed push: exit %d %s, want 0", r.code, r.stderr)
	}
}
