// Package enginetest holds Local, an engine.Engine for tests that runs each
// container's command, and each exec in a started container, on the host,
// in temporary directories that stand in for the volumes.
package enginetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

// Local is an engine that runs a container's Cmd on the host, with the
// host's sh, in place of the image. Each volume is a temporary directory,
// and every occurrence of a mount path (such as /workspace) in Cmd's
// arguments, in Workdir and in Env's values is rewritten to its volume's
// directory: an occurrence that begins a path, so not the /outpost of
// .outpost/bin/outpost. It records every Run for assertions, kills a run's process
// group at its Timeout, can be told that an image lacks git, and can be set
// unreachable. It is safe for concurrent use.
//
// A container Start creates is a record with no process of its own; each
// Exec in it is a host process group, with its paths rewritten as for Run.
// An exec runs as the test's user: ExecSpec.User is recorded, not applied,
// and a sh -c script finds chown a no-op, so that the root preparation of
// a task's volume succeeds on the host. Its PATH is the PathDirs, then the
// spec's PATH, then the host's, so that the host's tools are found.
type Local struct {
	mu          sync.Mutex
	unreachable bool
	noGit       map[string]bool
	volumes     map[string]string // name → directory
	// volumeRoot holds the volumes as <root>/<name> when set.
	volumeRoot string
	runs       []Run
	running    int

	pathDirs  []string
	failPull  string
	failStart string
	// failExec maps a part of a command line to the error of an exec
	// whose command line holds it.
	failExec   map[string]string
	removeHold *hold // holds the next Remove, see HoldRemove
	execHold   *hold // holds the next exec it matches, see HoldExec
	containers []*container
	execs      []ExecRecord
	nextID     int
}

// ContainerRecord is one container Start created, as given, and its
// state.
type ContainerRecord struct {
	ID       string
	Name     string
	Image    string
	Volumes  map[string]string
	CPUs     float64
	MemoryMB int
	// Network is the network the container was to join; the local engine
	// joins none.
	Network string
	// Running is true until the container is stopped or removed.
	Running bool
	// Removed is true once the container was removed.
	Removed bool
}

// ExecRecord is one exec, its spec as given, before any path was
// rewritten.
type ExecRecord struct {
	ContainerID string
	Cmd         []string
	Env         map[string]string
	Workdir     string
	User        string
	TTY         bool
}

// container is a started container: its record, the directories its mount
// paths stand for, a scratch directory and its live execs.
type container struct {
	rec     ContainerRecord
	mounts  map[string]string
	scratch string
	procs   map[*localProc]bool
}

// Run is one recorded run: the spec as given, before any path was
// rewritten, and its outcome.
type Run struct {
	Image   string
	Cmd     []string
	Env     map[string]string
	Volumes map[string]string
	Workdir string
	// ExitCode is the command's exit code, 127 for a command not found.
	ExitCode int
	// Started is when its process started.
	Started time.Time
	// TimedOut is true when the run reached its Timeout.
	TimedOut bool
	// Killed is true when the run's process group was killed, at its
	// Timeout, and KilledAfter is how long after its start that was.
	Killed      bool
	KilledAfter time.Duration
}

// Option sets up a local engine.
type Option func(*Local)

// WithVolumeRoot keeps each volume in the directory <root>/<name>, so a
// test can find it by name; without it a volume is a new temporary
// directory.
func WithVolumeRoot(root string) Option { return func(l *Local) { l.volumeRoot = root } }

// New returns a local engine with no volumes.
func New(opts ...Option) *Local {
	l := &Local{noGit: map[string]bool{}, volumes: map[string]string{}}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Close removes the directories of the volumes that still exist.
func (l *Local) Close() error {
	l.mu.Lock()
	dirs := slices.Collect(maps.Values(l.volumes))
	clear(l.volumes)
	l.mu.Unlock()
	var errs []error
	for _, dir := range dirs {
		errs = append(errs, os.RemoveAll(dir))
	}
	return errors.Join(errs...)
}

// SetUnreachable makes every later call fail as an engine that does not
// answer, or, with false, answer again.
func (l *Local) SetUnreachable(unreachable bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.unreachable = unreachable
}

// SetLacksGit makes the image one without git: a run of it whose command
// is git, or a sh -c script calling git, finds no git and exits 127.
func (l *Local) SetLacksGit(image string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noGit[image] = true
}

// Runs returns a copy of every run so far, in order.
func (l *Local) Runs() []Run {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Run, len(l.runs))
	for i, r := range l.runs {
		r.Cmd = slices.Clone(r.Cmd)
		r.Env = maps.Clone(r.Env)
		r.Volumes = maps.Clone(r.Volumes)
		out[i] = r
	}
	return out
}

// Volumes returns the names of the volumes that exist, sorted.
func (l *Local) Volumes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(maps.Keys(l.volumes))
}

// VolumeDir returns the directory of the named volume, or "" when it does
// not exist.
func (l *Local) VolumeDir(name string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.volumes[name]
}

// Running returns how many runs are in progress.
func (l *Local) Running() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running
}

func (l *Local) check() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unreachable {
		return engine.Unreachable("the local engine is set unreachable")
	}
	return nil
}

// Ping answers unless the engine is set unreachable.
func (l *Local) Ping(context.Context) error { return l.check() }

// CreateVolume creates the named volume's directory; a volume that exists
// is an error.
func (l *Local) CreateVolume(_ context.Context, name string) error {
	if err := l.check(); err != nil {
		return err
	}
	l.mu.Lock()
	_, exists := l.volumes[name]
	l.mu.Unlock()
	if exists {
		return fmt.Errorf("volume %s exists", name)
	}
	var dir string
	var err error
	if l.volumeRoot != "" {
		dir = filepath.Join(l.volumeRoot, name)
		err = os.MkdirAll(dir, 0o755)
	} else {
		dir, err = os.MkdirTemp("", "outpost-volume-")
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.volumes[name]; ok {
		if l.volumeRoot == "" {
			os.RemoveAll(dir)
		}
		return fmt.Errorf("volume %s exists", name)
	}
	l.volumes[name] = dir
	return nil
}

// RemoveVolume removes the named volume and its directory; a volume that
// does not exist is an error.
func (l *Local) RemoveVolume(_ context.Context, name string) error {
	if err := l.check(); err != nil {
		return err
	}
	l.mu.Lock()
	dir, ok := l.volumes[name]
	delete(l.volumes, name)
	l.mu.Unlock()
	if !ok {
		return fmt.Errorf("no such volume %s", name)
	}
	return os.RemoveAll(dir)
}

// gitMissing is what a shell prints for a command it cannot find.
const gitMissing = "sh: git: not found"

// Run runs spec.Cmd on the host as described on Local and records it.
func (l *Local) Run(ctx context.Context, spec engine.RunSpec) (engine.Result, error) {
	if err := l.check(); err != nil {
		return engine.Result{}, err
	}
	if len(spec.Cmd) == 0 {
		return engine.Result{}, errors.New("no command to run")
	}
	l.mu.Lock()
	mounts := map[string]string{} // mount path → directory
	for name, path := range spec.Volumes {
		dir, ok := l.volumes[name]
		if !ok {
			l.mu.Unlock()
			return engine.Result{}, fmt.Errorf("no such volume %s", name)
		}
		mounts[path] = dir
	}
	noGit := l.noGit[spec.Image]
	l.running++
	l.mu.Unlock()

	rec := Run{
		Image:   spec.Image,
		Cmd:     slices.Clone(spec.Cmd),
		Env:     maps.Clone(spec.Env),
		Volumes: maps.Clone(spec.Volumes),
		Workdir: spec.Workdir,
	}
	res, err := l.run(ctx, spec, mounts, noGit, &rec)
	rec.ExitCode, rec.TimedOut = res.ExitCode, res.TimedOut

	l.mu.Lock()
	l.running--
	l.runs = append(l.runs, rec)
	l.mu.Unlock()
	return res, err
}

func (l *Local) run(ctx context.Context, spec engine.RunSpec, mounts map[string]string, noGit bool, rec *Run) (engine.Result, error) {
	rewrite := rewriter(mounts)
	args := make([]string, len(spec.Cmd))
	for i, a := range spec.Cmd {
		args[i] = rewrite(a)
	}
	if noGit {
		switch {
		case filepath.Base(args[0]) == "git":
			return engine.Result{ExitCode: 127, Output: gitMissing + "\n"}, nil
		case filepath.Base(args[0]) == "sh" && len(args) >= 3 && args[1] == "-c":
			args[2] = `git() { echo "` + gitMissing + `" >&2; return 127; }; ` + args[2]
		}
	}

	scratch, err := os.MkdirTemp("", "outpost-run-")
	if err != nil {
		return engine.Result{}, err
	}
	defer os.RemoveAll(scratch)
	workdir := rewrite(spec.Workdir)
	if workdir == "" {
		workdir = scratch
	}

	// The environment of a container: the spec's, with what a shell needs
	// to find its commands, and a home of its own, so that the host's git
	// configuration stays out.
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + scratch, "TMPDIR=" + os.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		env = append(env, k+"="+rewrite(spec.Env[k]))
	}

	var out bytes.Buffer
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = workdir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	start := time.Now()
	rec.Started = start
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return engine.Result{ExitCode: 127, Output: "sh: " + spec.Cmd[0] + ": not found\n"}, nil
		}
		return engine.Result{}, err
	}
	pgid := cmd.Process.Pid
	killGroup := func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }

	// Wait's error is dropped: the exit code comes from ProcessState, and a
	// command whose background children hold its output past WaitDelay
	// answers ErrWaitDelay, which a container's command may do.
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	var timeout <-chan time.Time
	if spec.Timeout > 0 {
		timer := time.NewTimer(spec.Timeout)
		defer timer.Stop()
		timeout = timer.C
	}
	var timedOut bool
	var ctxErr error
	select {
	case <-done:
	case <-timeout:
		killGroup()
		timedOut = true
		rec.Killed, rec.KilledAfter = true, time.Since(start)
		<-done
	case <-ctx.Done():
		killGroup()
		ctxErr = ctx.Err()
		<-done
	}
	// A container's processes end with it: whatever the command left in
	// the background goes too.
	killGroup()
	if ctxErr != nil {
		return engine.Result{}, fmt.Errorf("running %s: %w", spec.Cmd[0], ctxErr)
	}
	res := engine.Result{
		ExitCode: cmd.ProcessState.ExitCode(),
		Output:   engine.LastLines(out.String(), engine.OutputLines),
		TimedOut: timedOut,
	}
	return res, nil
}

// rewriter returns a function that replaces every occurrence of a mount
// path with its directory, the longest path first, so that /workspace/sub
// mounted beside /workspace keeps its own directory. An occurrence counts
// only where a path begins: at the start, or after a character that
// cannot be part of a path, and followed by the end, a slash or such a
// character.
func rewriter(mounts map[string]string) func(string) string {
	paths := slices.Collect(maps.Keys(mounts))
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
	if len(paths) == 0 {
		return func(s string) string { return s }
	}
	return func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); {
			matched := false
			if i == 0 || !pathByte(s[i-1]) {
				for _, p := range paths {
					end := i + len(p)
					if strings.HasPrefix(s[i:], p) && (end == len(s) || s[end] == '/' || !pathByte(s[end])) {
						b.WriteString(mounts[p])
						i, matched = end, true
						break
					}
				}
			}
			if !matched {
				b.WriteByte(s[i])
				i++
			}
		}
		return b.String()
	}
}

// pathByte reports whether c can be part of a path's component or its
// separator.
func pathByte(c byte) bool {
	return c == '/' || c == '.' || c == '_' || c == '-' || c == '~' ||
		'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

// PathDirs adds directories to the front of every later exec's PATH, in
// the order given, after those added before.
func (l *Local) PathDirs(dirs ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pathDirs = append(l.pathDirs, dirs...)
}

// FailPull makes every later Start fail with msg, as an image that cannot
// be pulled, until Clear.
func (l *Local) FailPull(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failPull = msg
}

// FailStart makes every later Start fail with msg, as a container the
// engine cannot start, until Clear.
func (l *Local) FailStart(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failStart = msg
}

// execFailure is the error FailExec set for the command, nil for none.
// The caller holds l.mu.
func (l *Local) execFailure(cmd []string) error {
	line := strings.Join(cmd, " ")
	for match, msg := range l.failExec {
		if strings.Contains(line, match) {
			return errors.New(msg)
		}
	}
	return nil
}

// FailExec makes every later exec whose command line, its words joined
// by spaces, contains match fail with msg, until Clear.
func (l *Local) FailExec(match, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failExec == nil {
		l.failExec = map[string]string{}
	}
	l.failExec[match] = msg
}

// hold is a call held by HoldRemove or HoldExec: started is closed when
// the call begins to wait, and release ends the wait. match is the part
// of the command line of the exec HoldExec holds.
type hold struct {
	match   string
	started chan struct{}
	release chan struct{}
}

// newHold is a hold of the call match names, its started channel and its
// release, which may be called more than once.
func newHold(match string) (*hold, <-chan struct{}, func()) {
	h := &hold{match: match, started: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	return h, h.started, func() { once.Do(func() { close(h.release) }) }
}

// wait closes started and waits until the hold is released.
func (h *hold) wait() {
	close(h.started)
	<-h.release
}

// HoldRemove makes the next Remove wait, before it does anything, until
// release is called; started is closed when that Remove begins to wait.
func (l *Local) HoldRemove() (started <-chan struct{}, release func()) {
	h, started, release := newHold("")
	l.mu.Lock()
	l.removeHold = h
	l.mu.Unlock()
	return started, release
}

// HoldExec makes the next exec whose command line, its words joined by
// spaces, contains match wait, once recorded and before it runs, until
// release is called; started is closed when that exec begins to wait.
func (l *Local) HoldExec(match string) (started <-chan struct{}, release func()) {
	h, started, release := newHold(match)
	l.mu.Lock()
	l.execHold = h
	l.mu.Unlock()
	return started, release
}

// Clear undoes FailPull and FailStart.
func (l *Local) Clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failPull, l.failStart, l.failExec = "", "", nil
}

// Containers returns a copy of every container started so far, in order,
// with its state.
func (l *Local) Containers() []ContainerRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ContainerRecord, len(l.containers))
	for i, c := range l.containers {
		r := c.rec
		r.Volumes = maps.Clone(r.Volumes)
		out[i] = r
	}
	return out
}

// Execs returns a copy of every exec so far, in order.
func (l *Local) Execs() []ExecRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ExecRecord, len(l.execs))
	for i, e := range l.execs {
		e.Cmd = slices.Clone(e.Cmd)
		e.Env = maps.Clone(e.Env)
		out[i] = e
	}
	return out
}

// EnsureVolume creates the named volume unless it exists, which it keeps.
func (l *Local) EnsureVolume(ctx context.Context, name string) (bool, error) {
	if err := l.check(); err != nil {
		return false, err
	}
	l.mu.Lock()
	_, ok := l.volumes[name]
	l.mu.Unlock()
	if ok {
		return false, nil
	}
	if err := l.CreateVolume(ctx, name); err != nil {
		if l.VolumeDir(name) != "" {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Start records a running container of spec: its volumes must exist and
// its name must not be another running or stopped container's. It fails
// with the message FailPull or FailStart set.
func (l *Local) Start(_ context.Context, spec engine.ContainerSpec) (string, error) {
	if err := l.check(); err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failPull != "" {
		return "", errors.New(l.failPull)
	}
	if l.failStart != "" {
		return "", errors.New(l.failStart)
	}
	for _, c := range l.containers {
		if !c.rec.Removed && c.rec.Name == spec.Name {
			return "", fmt.Errorf("the container name %s is already in use", spec.Name)
		}
	}
	mounts := map[string]string{}
	for name, path := range spec.Volumes {
		dir, ok := l.volumes[name]
		if !ok {
			return "", fmt.Errorf("no such volume %s", name)
		}
		mounts[path] = dir
	}
	scratch, err := os.MkdirTemp("", "outpost-container-")
	if err != nil {
		return "", err
	}
	l.nextID++
	c := &container{
		rec: ContainerRecord{
			ID: fmt.Sprintf("local-%d", l.nextID), Name: spec.Name, Image: spec.Image,
			Volumes: maps.Clone(spec.Volumes), CPUs: spec.CPUs, MemoryMB: spec.MemoryMB, Network: spec.Network, Running: true,
		},
		mounts:  mounts,
		scratch: scratch,
		procs:   map[*localProc]bool{},
	}
	l.containers = append(l.containers, c)
	return c.rec.ID, nil
}

// find returns the container of the id; l.mu is held.
func (l *Local) find(id string) *container {
	for _, c := range l.containers {
		if c.rec.ID == id && !c.rec.Removed {
			return c
		}
	}
	return nil
}

// Stop kills the process group of every exec of the container id and marks
// it stopped.
func (l *Local) Stop(_ context.Context, id string) error {
	if err := l.check(); err != nil {
		return err
	}
	l.mu.Lock()
	c := l.find(id)
	if c == nil {
		l.mu.Unlock()
		return fmt.Errorf("no such container %s", id)
	}
	c.rec.Running = false
	procs := slices.Collect(maps.Keys(c.procs))
	l.mu.Unlock()
	for _, p := range procs {
		_ = p.Kill()
		_, _ = p.Wait()
	}
	return nil
}

// Remove stops the container id and marks it removed; its volumes stay. A
// container that does not exist is no error.
func (l *Local) Remove(ctx context.Context, id string) error {
	if err := l.check(); err != nil {
		return err
	}
	l.mu.Lock()
	h := l.removeHold
	l.removeHold = nil
	l.mu.Unlock()
	if h != nil {
		h.wait()
	}
	l.mu.Lock()
	c := l.find(id)
	l.mu.Unlock()
	if c == nil {
		return nil
	}
	if err := l.Stop(ctx, id); err != nil {
		return err
	}
	l.mu.Lock()
	c.rec.Removed = true
	l.mu.Unlock()
	return os.RemoveAll(c.scratch)
}

// noChown makes chown a no-op in a sh -c script: the test's user cannot
// give files away.
const noChown = "chown() { :; }; "

// Exec starts spec.Cmd on the host in a process group of its own, as
// described on Local, and records it.
func (l *Local) Exec(_ context.Context, id string, spec engine.ExecSpec) (engine.Proc, error) {
	if err := l.check(); err != nil {
		return nil, err
	}
	if len(spec.Cmd) == 0 {
		return nil, errors.New("no command to run")
	}
	l.mu.Lock()
	c := l.find(id)
	if c == nil || !c.rec.Running {
		l.mu.Unlock()
		return nil, fmt.Errorf("no running container %s", id)
	}
	if err := l.execFailure(spec.Cmd); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	noGit := l.noGit[c.rec.Image]
	pathDirs := slices.Clone(l.pathDirs)
	l.execs = append(l.execs, ExecRecord{
		ContainerID: id, Cmd: slices.Clone(spec.Cmd), Env: maps.Clone(spec.Env), Workdir: spec.Workdir, User: spec.User, TTY: spec.TTY,
	})
	held := l.execHold
	if held != nil && strings.Contains(strings.Join(spec.Cmd, " "), held.match) {
		l.execHold = nil
	} else {
		held = nil
	}
	l.mu.Unlock()
	if held != nil {
		held.wait()
	}

	rewrite := rewriter(c.mounts)
	args := make([]string, len(spec.Cmd))
	for i, a := range spec.Cmd {
		args[i] = rewrite(a)
	}
	if filepath.Base(args[0]) == "sh" && len(args) >= 3 && args[1] == "-c" {
		args[2] = noChown + args[2]
		if noGit {
			args[2] = `git() { echo "` + gitMissing + `" >&2; return 127; }; ` + args[2]
		}
	}
	workdir := rewrite(spec.Workdir)
	if workdir == "" {
		workdir = c.scratch
	}
	env := map[string]string{
		"HOME": c.scratch, "TMPDIR": os.TempDir(), "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0",
	}
	for k, v := range spec.Env {
		env[k] = rewrite(v)
	}
	path := slices.Clone(pathDirs)
	if p := spec.Env["PATH"]; p != "" {
		path = append(path, p)
	}
	env["PATH"] = strings.Join(append(path, os.Getenv("PATH")), string(os.PathListSeparator))

	// The command is looked up on the exec's PATH, not the test's.
	name, err := lookPath(args[0], env["PATH"])
	if err != nil {
		return nil, fmt.Errorf("exec %s: %w", spec.Cmd[0], err)
	}
	cmd := exec.Command(name, args[1:]...)
	cmd.Dir = workdir
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	if spec.TTY {
		return l.startTTY(c, cmd, spec)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The exec's streams are OS pipes the caller reads to their end,
	// independently of when the process is reaped.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	files := []*os.File{stdinR, stdoutW}
	var stderrR, stderrW *os.File
	if spec.MergeStderr {
		cmd.Stderr = stdoutW
	} else {
		if stderrR, stderrW, err = os.Pipe(); err != nil {
			for _, f := range append(files, stdinW, stdoutR) {
				f.Close()
			}
			return nil, err
		}
		files = append(files, stderrW)
		cmd.Stderr = stderrW
	}
	cmd.Stdin, cmd.Stdout = stdinR, stdoutW

	p := &localProc{stdin: stdinW, stdout: &closeAtEOF{f: stdoutR}, done: make(chan struct{})}
	if stderrR != nil {
		p.stderr = &closeAtEOF{f: stderrR}
	}
	startErr := cmd.Start()
	// The child holds its ends now; the parent's copies would keep the
	// output from ending.
	for _, f := range files {
		f.Close()
	}
	if startErr != nil {
		stdinW.Close()
		stdoutR.Close()
		if stderrR != nil {
			stderrR.Close()
		}
		if errors.Is(startErr, exec.ErrNotFound) || errors.Is(startErr, os.ErrNotExist) {
			return nil, fmt.Errorf("exec %s: command not found", spec.Cmd[0])
		}
		return nil, startErr
	}
	p.pgid = cmd.Process.Pid

	l.mu.Lock()
	c.procs[p] = true
	l.running++
	l.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		p.code = exitCode(cmd.ProcessState)
		_ = stdinW.Close()
		l.mu.Lock()
		delete(c.procs, p)
		l.running--
		l.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

// startTTY starts cmd on a new pseudo-terminal, the leader of a session of
// its own whose controlling terminal it is.
func (l *Local) startTTY(c *container, cmd *exec.Cmd, spec engine.ExecSpec) (engine.Proc, error) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	startErr := cmd.Start()
	tty.Close()
	if startErr != nil {
		ptmx.Close()
		if errors.Is(startErr, exec.ErrNotFound) || errors.Is(startErr, os.ErrNotExist) {
			return nil, fmt.Errorf("exec %s: command not found", spec.Cmd[0])
		}
		return nil, startErr
	}
	p := &localProc{pgid: cmd.Process.Pid, tty: ptmx, ttyIn: ttyStdin{f: ptmx}, ttyOut: ttyOutput{f: ptmx}, done: make(chan struct{})}
	l.mu.Lock()
	c.procs[p] = true
	l.running++
	l.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		p.code = exitCode(cmd.ProcessState)
		l.mu.Lock()
		delete(c.procs, p)
		l.running--
		l.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

// lookPath finds the executable file name in the directories of path,
// as a shell would; a name with a slash is taken as it is.
func lookPath(name, path string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		file := filepath.Join(dir, name)
		if info, err := os.Stat(file); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return file, nil
		}
	}
	return "", errors.New("command not found")
}

// exitCode is a process's exit code, 128 plus the signal's number for one
// a signal ended, as a container engine reports it.
func exitCode(st *os.ProcessState) int {
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return st.ExitCode()
}

// localProc is an exec of a Local engine.
type localProc struct {
	pgid   int
	stdin  *os.File
	stdout *closeAtEOF
	stderr *closeAtEOF
	// tty is the pseudo-terminal of an exec on one, which ttyIn and
	// ttyOut write and read.
	tty    *os.File
	ttyIn  ttyStdin
	ttyOut ttyOutput
	done   chan struct{}
	code   int
}

func (p *localProc) Stdin() io.WriteCloser {
	if p.tty != nil {
		return p.ttyIn
	}
	return p.stdin
}

func (p *localProc) Stdout() io.Reader {
	if p.tty != nil {
		return p.ttyOut
	}
	return p.stdout
}

func (p *localProc) Stderr() io.Reader {
	if p.stderr == nil {
		return nil
	}
	return p.stderr
}

// Wait waits for the exec's process to end; what it left running in its
// group goes on until the group is killed.
func (p *localProc) Wait() (int, error) {
	<-p.done
	return p.code, nil
}

// Kill kills the exec's process group.
func (p *localProc) Kill() error {
	err := syscall.Kill(-p.pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// closeAtEOF reads a pipe and closes it at its end.
type closeAtEOF struct{ f *os.File }

func (c *closeAtEOF) Read(b []byte) (int, error) {
	n, err := c.f.Read(b)
	if err == io.EOF {
		c.f.Close()
	}
	return n, err
}

// Address answers 127.0.0.1:<port>: an exec of a container is a host
// process, listening on the host's interfaces. A container that is not
// running answers an error.
func (l *Local) Address(_ context.Context, id string, port int) (string, error) {
	if err := l.check(); err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.find(id); c == nil || !c.rec.Running {
		return "", fmt.Errorf("container %s is not running", id)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

// Resize sets the size of the exec's pseudo-terminal.
func (p *localProc) Resize(cols, rows int) error {
	if p.tty == nil {
		return errors.New("the exec has no terminal")
	}
	return pty.Setsize(p.tty, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

// ttyStdin writes to an exec's pseudo-terminal; closing it leaves the
// terminal open for the output, which ends with the exec.
type ttyStdin struct{ f *os.File }

func (s ttyStdin) Write(b []byte) (int, error) { return s.f.Write(b) }
func (s ttyStdin) Close() error                { return nil }

// ttyOutput reads an exec's pseudo-terminal and ends, closing it, when
// the terminal does: once no process holds it, the read fails (EIO on
// Linux).
type ttyOutput struct{ f *os.File }

func (o ttyOutput) Read(b []byte) (int, error) {
	n, err := o.f.Read(b)
	if err != nil {
		o.f.Close()
		return n, io.EOF
	}
	return n, nil
}
