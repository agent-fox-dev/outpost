package guard_test

import (
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// gitHost serves the bare repositories under root over git's smart HTTP,
// pushes included.
func gitHost(t *testing.T, root string) http.Handler {
	t.Helper()
	execPath := strings.TrimSpace(gitOut(t, "", "--exec-path"))
	return &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=a"},
	}
}

// gitOut runs git in dir and answers its output.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

// refOf is the object the ref names in the repository, "" when none.
func refOf(t *testing.T, repo, ref string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "-q", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// asked counts task n's requests.
func (g *guarded) asked(t *testing.T, n int64) int {
	t.Helper()
	var count int
	if err := g.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_asks WHERE task_number = ?`, n).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// A push that reaches a host the proxy intercepts is checked ref by ref
// there, so a script that skips the pre-push hook pushes nothing but the
// task's branch unasked; a push allowed at the hook passes without a
// second ask.
func TestProxy_PushSkippingTheHook(t *testing.T) {
	t.Parallel()
	up := newUpstream(t)
	root := t.TempDir()
	bare := filepath.Join(root, "o", "r.git")
	gitOut(t, "", "init", "-q", "--bare", bare)
	gitOut(t, bare, "config", "http.receivepack", "true")
	up.tls.Handle("github.com", gitHost(t, root))
	g := newGuarded(t, func(o *server.Options) { o.EgressDial, o.UpstreamRoots = up.dial, up.tls.Roots() })
	// github.com is a host the task may reach, as a GitHub hub's is.
	if r := g.Do(t, http.MethodPatch, "/api/v1/workspaces/"+g.Workspace, g.Admin.Key, map[string]any{
		"allowed_hosts": []string{"h.example", "github.com"},
	}); r.Status != http.StatusOK {
		t.Fatalf("allowing github.com: status %d %s", r.Status, r.Body)
	}
	n, _ := g.task(t, nil)
	g.setReviewer(t, n, "refuse")
	g.identify(t, n)
	repo := filepath.Join(g.Local.VolumeDir(tasks.ContainerName(n)), "repo")
	gitOut(t, repo, "push", "-q", "--no-verify", bare, "HEAD:refs/heads/main")
	before := refOf(t, bare, "refs/heads/main")
	const remote = "https://github.com/o/r.git"

	// A script's push past the hook to another branch is held at the proxy.
	script := commit + " && git push --no-verify " + remote + " HEAD:main\n"
	if err := os.WriteFile(filepath.Join(repo, "push.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	g.send(t, n, bashCall("sh push.sh"))
	id := g.heldPush(t, n, "push to refs/heads/main on github.com")
	req, _ := g.requestOf(t, n, id)
	g.answer(t, req, "no")
	g.WaitState(t, n, "idle")
	if got := refOf(t, bare, "refs/heads/main"); got != before {
		t.Fatalf("the script's push past the hook moved the remote's main from %s to %s", before, got)
	}

	// The task's own branch passes the proxy at once.
	script = "git push --no-verify " + remote + " HEAD:refs/heads/outpost/" + itoa(n) + "\n"
	if err := os.WriteFile(filepath.Join(repo, "own.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	g.send(t, n, bashCall("sh own.sh"))
	g.WaitState(t, n, "idle")
	if got, want := refOf(t, bare, "refs/heads/outpost/"+itoa(n)), refOf(t, repo, "HEAD"); got != want {
		t.Fatalf("the task's own branch on the remote is %q, want %q", got, want)
	}

	// A git push the owner allowed is checked again by its hook and by the
	// proxy, and neither asks a second time.
	asks := g.asked(t, n)
	command := commit + " && git push " + remote + " HEAD:main"
	g.send(t, n, bashCall(command))
	id = g.heldPush(t, n, command)
	req, _ = g.requestOf(t, n, id)
	g.answer(t, req, "yes")
	g.WaitState(t, n, "idle")
	if got, want := refOf(t, bare, "refs/heads/main"), refOf(t, repo, "HEAD"); got != want {
		t.Fatalf("the allowed push left the remote's main at %s, want %s", got, want)
	}
	if got := g.asked(t, n); got != asks+1 {
		t.Fatalf("the allowed push asked %d times, want once", got-asks)
	}
}
