package gitrepo_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper="}, args...)...)
	cmd.Dir = dir
	cmd.Env = gitrepo.Env()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestRepo_CommitsAndBranches(t *testing.T) {
	r := gitrepo.New(t)
	if got := r.Branches(); !slices.Equal(got, []string{"main"}) {
		t.Fatalf("a new repository's branches %v, want [main]", got)
	}
	first := r.Head("main")
	second := r.Commit(t, "main", map[string]string{"health.sh": "exit 1\n"}, "Break the health command")
	if second == first || r.Head("main") != second {
		t.Fatalf("main is at %s after a commit, want a new commit after %s", r.Head("main"), first)
	}
	dev := r.Commit(t, "dev", map[string]string{"x": "y"}, "Start dev")
	if got := r.Branches(); !slices.Equal(got, []string{"dev", "main"}) || r.Head("dev") != dev {
		t.Fatalf("branches %v after committing to dev", got)
	}
	r.DeleteBranch(t, "dev")
	if r.Head("dev") != "" || r.Head("nope") != "" {
		t.Fatal("a deleted or missing branch has a head")
	}
}

func TestServeHTTP_ClonesAndPushesWithTheCredential(t *testing.T) {
	r := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", r, gitrepo.WithCredential("deploy", "s3cret"))
	dir := t.TempDir()
	authed := strings.Replace(srv.RepoURL(), "http://", "http://deploy:s3cret@", 1)
	if out, err := git(t, dir, "clone", strings.Replace(srv.RepoURL(), "http://", "http://deploy:wrong@", 1), "denied"); err == nil {
		t.Fatalf("a clone with a wrong password succeeded:\n%s", out)
	}
	if out, err := git(t, dir, "clone", authed, "work"); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	work := filepath.Join(dir, "work")
	if data, err := os.ReadFile(filepath.Join(work, "README.md")); err != nil || string(data) != gitrepo.Readme {
		t.Fatalf("README.md %q (%v)", data, err)
	}
	if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "new.txt"}, {"commit", "-q", "-m", "Add a file"}, {"push", "-q", "origin", "main"}} {
		if out, err := git(t, work, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	head, _ := git(t, work, "rev-parse", "HEAD")
	if got := r.Head("main"); got != strings.TrimSpace(head) {
		t.Fatalf("the repository's main is %s after the push, want %s", got, head)
	}

	// The address can be served again once closed.
	addr := srv.Addr
	srv.Close()
	again := gitrepo.ServeHTTP(t, addr, r)
	if out, err := git(t, dir, "ls-remote", again.RepoURL()); err != nil || !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("ls-remote of the server on the same address: %v\n%s", err, out)
	}
}

func TestSilentListener_AcceptsAndNeverAnswers(t *testing.T) {
	l := gitrepo.SilentListener(t, "127.0.0.1:0")
	c, err := net.Dial("tcp", l.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("the silent listener answered (%d bytes, %v)", n, err)
	}
	if got := l.Connections(); got != 1 {
		t.Fatalf("Connections() = %d, want 1", got)
	}
}
