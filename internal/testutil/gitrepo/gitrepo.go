// Package gitrepo makes bare git repositories for tests and serves them
// over git's smart HTTP protocol through git http-backend.
package gitrepo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// DefaultBranch is the branch every new repository starts with.
const DefaultBranch = "main"

// Readme is the content of the README.md of a new repository's one commit.
const Readme = "# demo\n\nA repository for Outpost's tests.\n"

// isolatedEnv keeps the user's and the system's git configuration out of
// the repositories, and fixes who makes their commits.
var isolatedEnv = []string{
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_CONFIG_GLOBAL=" + os.DevNull,
	"GIT_AUTHOR_NAME=gitrepo", "GIT_AUTHOR_EMAIL=gitrepo@example.com",
	"GIT_COMMITTER_NAME=gitrepo", "GIT_COMMITTER_EMAIL=gitrepo@example.com",
	"GIT_TERMINAL_PROMPT=0",
}

// Env is the environment git runs with in the repositories of this
// package: the process's own, without the user's and the system's git
// configuration.
func Env() []string { return append(os.Environ(), isolatedEnv...) }

// Repo is a bare repository.
type Repo struct {
	// Dir is the bare repository's directory, ending in .git.
	Dir string

	mu sync.Mutex // serializes commits
}

// repoConfig is what every repository's config adds to git init's: it
// takes pushes over HTTP and never collects garbage or runs maintenance on
// its own.
const repoConfig = "[http]\n\treceivepack = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n"

// New makes a bare repository in a directory of the test's own, holding
// the branch main with one commit that adds README.md. It takes pushes over
// HTTP.
func New(t testing.TB) *Repo {
	t.Helper()
	r := &Repo{Dir: filepath.Join(t.TempDir(), "repo.git")}
	if _, err := run("", "", "init", "-q", "--bare", "--initial-branch="+DefaultBranch, r.Dir); err != nil {
		t.Fatalf("gitrepo: %v", err)
	}
	// The settings are appended to the config file git init wrote, as git
	// config would write them, without a process for each.
	cfg, err := os.OpenFile(filepath.Join(r.Dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("gitrepo: %v", err)
	}
	_, err = cfg.WriteString(repoConfig)
	if cerr := cfg.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatalf("gitrepo: %v", err)
	}
	r.Commit(t, DefaultBranch, map[string]string{"README.md": Readme}, "Start the repository")
	return r
}

// Commit writes files on top of branch, which starts at main's head when
// it does not exist, and returns the new commit.
func (r *Repo) Commit(t testing.TB, branch string, files map[string]string, message string) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	ref := "refs/heads/" + branch
	parent := r.head(ref)
	if parent == "" {
		parent = r.head("refs/heads/" + DefaultBranch)
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	var in strings.Builder
	fmt.Fprintf(&in, "commit %s\ncommitter gitrepo <gitrepo@example.com> %d +0000\ndata %d\n%s\n",
		ref, time.Now().Unix(), len(message)+1, message)
	if parent != "" {
		in.WriteString("from " + parent + "\n")
	}
	for _, p := range paths {
		fmt.Fprintf(&in, "M 100644 inline %s\ndata %d\n%s\n", p, len(files[p]), files[p])
	}
	if _, err := run(r.Dir, in.String(), "fast-import", "--quiet"); err != nil {
		t.Fatalf("gitrepo: committing to %s: %v", branch, err)
	}
	return r.head(ref)
}

// Head returns the commit branch points at, or "" when it does not exist.
func (r *Repo) Head(branch string) string {
	return r.head("refs/heads/" + branch)
}

func (r *Repo) head(ref string) string {
	out, err := run(r.Dir, "", "rev-parse", "-q", "--verify", ref+"^{commit}")
	if err != nil {
		return ""
	}
	return out
}

// ErrConflict is Merge's error for a commit that does not merge cleanly.
var ErrConflict = errors.New("merge conflict")

// Merge merges the commit sha into branch with a merge commit whose second
// parent is sha and whose message is message, and returns it. A sha of
// another repository is fetched from from first, with every branch of it;
// nil means this repository. A commit that does not merge cleanly wraps
// ErrConflict and changes nothing.
func (r *Repo) Merge(from *Repo, branch, sha, message string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if from != nil && from.Dir != r.Dir {
		if _, err := run(r.Dir, "", "fetch", "-q", from.Dir, "+refs/heads/*:refs/fetched/*"); err != nil {
			return "", err
		}
	}
	head := r.head("refs/heads/" + branch)
	if head == "" {
		return "", fmt.Errorf("no branch %s", branch)
	}
	tree, err := run(r.Dir, "", "merge-tree", "--write-tree", "--no-messages", head, sha)
	if err != nil {
		return "", fmt.Errorf("merging %s into %s: %w", sha, branch, ErrConflict)
	}
	tree, _, _ = strings.Cut(tree, "\n")
	commit, err := run(r.Dir, "", "commit-tree", tree, "-p", head, "-p", sha, "-m", message)
	if err != nil {
		return "", err
	}
	if _, err := run(r.Dir, "", "update-ref", "refs/heads/"+branch, commit, head); err != nil {
		return "", err
	}
	return commit, nil
}

// Revert commits on top of base's head a commit that undoes the merge
// commit merge against its first parent, as git revert -m 1 does, under
// branch, created or moved, and returns it.
func (r *Repo) Revert(branch, base, merge, message string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	head := r.head("refs/heads/" + base)
	if head == "" {
		return "", fmt.Errorf("no branch %s", base)
	}
	tree, err := run(r.Dir, "", "merge-tree", "--write-tree", "--no-messages", "--merge-base="+merge, head, merge+"^1")
	if err != nil {
		return "", fmt.Errorf("reverting %s on %s: %w", merge, base, ErrConflict)
	}
	tree, _, _ = strings.Cut(tree, "\n")
	commit, err := run(r.Dir, "", "commit-tree", tree, "-p", head, "-m", message)
	if err != nil {
		return "", err
	}
	if _, err := run(r.Dir, "", "update-ref", "refs/heads/"+branch, commit); err != nil {
		return "", err
	}
	return commit, nil
}

// Branches returns the names of the repository's branches, sorted.
func (r *Repo) Branches() []string {
	out, err := run(r.Dir, "", "for-each-ref", "--format=%(refname:strip=2)", "refs/heads/")
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// DeleteBranch removes branch from the repository.
func (r *Repo) DeleteBranch(t testing.TB, branch string) {
	t.Helper()
	if _, err := run(r.Dir, "", "update-ref", "-d", "refs/heads/"+branch); err != nil {
		t.Fatalf("gitrepo: %v", err)
	}
}

// Handler serves the repository over smart HTTP for the requests under
// prefix, the repository's path such as /repo.git. With a check, a request
// whose HTTP Basic credential check refuses is answered 401 with a
// WWW-Authenticate challenge, as a git host does.
func (r *Repo) Handler(prefix string, check func(user, password string) bool) http.Handler {
	cmd, err := httpBackend()
	backend := &cgi.Handler{
		Path:   cmd.path,
		Args:   cmd.args,
		Env:    append([]string{"GIT_PROJECT_ROOT=" + filepath.Dir(r.Dir), "GIT_HTTP_EXPORT_ALL=1"}, isolatedEnv...),
		Logger: log.New(io.Discard, "", 0),
		Stderr: io.Discard,
	}
	prefix = strings.TrimSuffix(prefix, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rest, ok := strings.CutPrefix(req.URL.Path, prefix)
		if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
			http.NotFound(w, req)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if check != nil {
			user, password, _ := req.BasicAuth()
			if !check(user, password) {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
		}
		req = req.Clone(req.Context())
		req.URL.Path = "/" + filepath.Base(r.Dir) + rest
		req.URL.RawPath = ""
		backend.ServeHTTP(w, req)
	})
}

// httpBackend answers the command that serves a request: git-http-backend
// from git's exec path, which git http-backend would run, without the git
// process that finds it; or git http-backend where it is not there.
var httpBackend = sync.OnceValues(func() (cgiCommand, error) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return cgiCommand{}, err
	}
	if out, err := exec.Command(gitBin, "--exec-path").Output(); err == nil {
		bin := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
		if info, err := os.Stat(bin); err == nil && info.Mode()&0o111 != 0 {
			return cgiCommand{path: bin}, nil
		}
	}
	return cgiCommand{path: gitBin, args: []string{"http-backend"}}, nil
})

// cgiCommand is a command a cgi.Handler runs.
type cgiCommand struct {
	path string
	args []string
}

// RepoPath is the path a Server serves its repository at.
const RepoPath = "/repo.git"

// Server serves a repository over HTTP.
type Server struct {
	// Addr is the address it listens on, host:port.
	Addr string

	srv *http.Server
	ln  net.Listener
}

// Option configures ServeHTTP.
type Option func(*serveConfig)

type serveConfig struct {
	user, password string
	latency        time.Duration
}

// WithCredential makes the server take only requests whose HTTP Basic
// credential is user and password; an empty user accepts any user name.
func WithCredential(user, password string) Option {
	return func(c *serveConfig) { c.user, c.password = user, password }
}

// WithLatency makes the server wait d before it answers each request, as
// a slow or distant hub would.
func WithLatency(d time.Duration) Option {
	return func(c *serveConfig) { c.latency = d }
}

// ServeHTTP serves the repository over HTTP at RepoPath on addr, such as
// 127.0.0.1:0 for a free loopback port, or the address of a server closed
// before, until the test ends or Close.
func ServeHTTP(t testing.TB, addr string, r *Repo, opts ...Option) *Server {
	t.Helper()
	var cfg serveConfig
	for _, o := range opts {
		o(&cfg)
	}
	var check func(string, string) bool
	if cfg.password != "" {
		check = func(user, password string) bool {
			return password == cfg.password && (cfg.user == "" || user == cfg.user)
		}
	}
	ln, err := listen(addr)
	if err != nil {
		t.Fatalf("gitrepo: listening on %s: %v", addr, err)
	}
	h := r.Handler(RepoPath, check)
	if cfg.latency > 0 {
		inner := h
		h = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			time.Sleep(cfg.latency)
			inner.ServeHTTP(w, req)
		})
	}
	s := &Server{Addr: ln.Addr().String(), ln: ln, srv: &http.Server{Handler: h}}
	go func() { _ = s.srv.Serve(ln) }()
	t.Cleanup(s.Close)
	return s
}

// URL is the server's base URL, http://<Addr>.
func (s *Server) URL() string { return "http://" + s.Addr }

// RepoURL is the repository's clone URL, http://<Addr>/repo.git.
func (s *Server) RepoURL() string { return s.URL() + RepoPath }

// Close stops the server and frees its address.
func (s *Server) Close() { _ = s.srv.Close() }

// listen listens on addr, retrying for a moment while a server closed just
// before still holds it.
func listen(addr string) (net.Listener, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil || time.Now().After(deadline) {
			return ln, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Listener accepts connections and never answers them: a host that takes a
// connection and goes silent. It counts what it accepted.
type Listener struct {
	// Addr is the address it listens on, host:port.
	Addr string

	ln       net.Listener
	mu       sync.Mutex
	conns    []net.Conn
	accepted int
	done     chan struct{}
}

// SilentListener listens on addr until the test ends or Close.
func SilentListener(t testing.TB, addr string) *Listener {
	t.Helper()
	ln, err := listen(addr)
	if err != nil {
		t.Fatalf("gitrepo: listening on %s: %v", addr, err)
	}
	l := &Listener{Addr: ln.Addr().String(), ln: ln, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.mu.Lock()
			l.conns = append(l.conns, c)
			l.accepted++
			l.mu.Unlock()
		}
	}()
	t.Cleanup(l.Close)
	return l
}

// URL is http://<Addr>.
func (l *Listener) URL() string { return "http://" + l.Addr }

// Connections is how many connections it accepted.
func (l *Listener) Connections() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepted
}

// Close stops listening and closes the connections it holds.
func (l *Listener) Close() {
	_ = l.ln.Close()
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func run(dir, stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = Env()
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// RefusePushes makes the bare repository at dir refuse every push, with a
// pre-receive hook, or accept them again.
func RefusePushes(dir string, refuse bool) {
	hook := filepath.Join(dir, "hooks", "pre-receive")
	if !refuse {
		_ = os.Remove(hook)
		return
	}
	_ = os.MkdirAll(filepath.Dir(hook), 0o755)
	_ = os.WriteFile(hook, []byte("#!/bin/sh\necho 'pushes to this repository are refused' >&2\nexit 1\n"), 0o755)
}
