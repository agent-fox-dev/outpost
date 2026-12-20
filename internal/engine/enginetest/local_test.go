package enginetest_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
)

// The local engine is an engine.Engine.
var _ engine.Engine = (*enginetest.Local)(nil)

func newLocal(t *testing.T) *enginetest.Local {
	t.Helper()
	l := enginetest.New()
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func createVolume(t *testing.T, l *enginetest.Local, name string) string {
	t.Helper()
	if err := l.CreateVolume(context.Background(), name); err != nil {
		t.Fatalf("CreateVolume(%s): %v", name, err)
	}
	dir := l.VolumeDir(name)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("volume %s has no directory (%q, %v)", name, dir, err)
	}
	return dir
}

func TestLocal_RunsTheCommandOnTheVolumeAtItsMountPath(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	dir := createVolume(t, l, "repo")

	res, err := l.Run(ctx, engine.RunSpec{
		Image:   "alpine",
		Cmd:     []string{"sh", "-c", `echo hello > /workspace/greeting; pwd; echo "$WHERE"`},
		Env:     map[string]string{"WHERE": "/workspace/sub"},
		Volumes: map[string]string{"repo": "/workspace"},
		Workdir: "/workspace",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("result %+v, want exit code 0", res)
	}
	got, err := os.ReadFile(filepath.Join(dir, "greeting"))
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("the volume's greeting = %q (%v), want hello", got, err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	lines := strings.Split(strings.TrimSpace(res.Output), "\n")
	if len(lines) != 2 {
		t.Fatalf("output %q, want two lines", res.Output)
	}
	if lines[0] != dir && lines[0] != real {
		t.Errorf("the working directory was %q, want the volume's directory %q", lines[0], dir)
	}
	if lines[1] != dir+"/sub" {
		t.Errorf("WHERE was %q, want %q", lines[1], dir+"/sub")
	}

	// A second container sees what the first left in the volume.
	res, err = l.Run(ctx, engine.RunSpec{
		Image:   "alpine",
		Cmd:     []string{"cat", "/workspace/greeting"},
		Volumes: map[string]string{"repo": "/workspace"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || res.Output != "hello\n" {
		t.Fatalf("reading the volume again: %+v", res)
	}
}

func TestLocal_ExitCodeAndTheLastLinesOfOutput(t *testing.T) {
	l := newLocal(t)
	res, err := l.Run(context.Background(), engine.RunSpec{
		Image: "alpine",
		Cmd:   []string{"sh", "-c", "seq 1 250; echo oops >&2; exit 3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.TimedOut {
		t.Fatalf("result exit %d timed out %v, want exit 3", res.ExitCode, res.TimedOut)
	}
	var want []string
	for i := 52; i <= 250; i++ {
		want = append(want, strconv.Itoa(i))
	}
	want = append(want, "oops")
	if res.Output != strings.Join(want, "\n")+"\n" {
		t.Fatalf("output holds %d lines, want the last 200 (52 to 250 and oops):\n%s", strings.Count(res.Output, "\n"), res.Output)
	}

	res, err = l.Run(context.Background(), engine.RunSpec{Image: "alpine", Cmd: []string{"no-such-command-anywhere"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 127 {
		t.Fatalf("a command that does not exist exited %d, want 127", res.ExitCode)
	}
}

func TestLocal_TimeoutKillsTheProcessGroup(t *testing.T) {
	l := newLocal(t)
	dir := createVolume(t, l, "scratch")
	const timeout = 300 * time.Millisecond
	start := time.Now()
	res, err := l.Run(context.Background(), engine.RunSpec{
		Image:   "alpine",
		Cmd:     []string{"sh", "-c", "sleep 30 & echo $! > /data/child; echo started; sleep 30"},
		Volumes: map[string]string{"scratch": "/data"},
		Timeout: timeout,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Fatalf("result %+v, want TimedOut", res)
	}
	if elapsed > timeout+time.Second {
		t.Fatalf("the run took %v, want it ended at its %v timeout", elapsed, timeout)
	}
	runs := l.Runs()
	if len(runs) != 1 || !runs[0].Killed || !runs[0].TimedOut {
		t.Fatalf("runs %+v, want one run recorded killed at its timeout", runs)
	}
	if after := runs[0].KilledAfter; after < timeout || after > timeout+500*time.Millisecond {
		t.Fatalf("the kill was recorded %v after the start, want at the %v timeout", after, timeout)
	}
	if n := l.Running(); n != 0 {
		t.Fatalf("%d processes still running after the timeout", n)
	}
	data, err := os.ReadFile(filepath.Join(dir, "child"))
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	gone := false
	for range 50 {
		if err := syscall.Kill(child, 0); errors.Is(err, syscall.ESRCH) {
			gone = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !gone {
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Fatalf("the background process %d of the timed-out run is still alive", child)
	}
}

func TestLocal_AnImageWithoutGit(t *testing.T) {
	l := newLocal(t)
	l.SetLacksGit("bare-image")
	ctx := context.Background()
	for _, cmd := range [][]string{
		{"git", "--version"},
		{"sh", "-c", "git --version"},
	} {
		res, err := l.Run(ctx, engine.RunSpec{Image: "bare-image", Cmd: cmd})
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 127 || !strings.Contains(res.Output, "git: not found") {
			t.Errorf("%v in an image without git: %+v, want exit 127 and git: not found", cmd, res)
		}
	}
	res, err := l.Run(ctx, engine.RunSpec{Image: "bare-image", Cmd: []string{"sh", "-c", "echo fine"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("a command without git in that image: %+v, %v", res, err)
	}
	res, err = l.Run(ctx, engine.RunSpec{Image: "full-image", Cmd: []string{"git", "--version"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("git in another image: %+v, %v", res, err)
	}
}

func TestLocal_Unreachable(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	l.SetUnreachable(true)
	_, runErr := l.Run(ctx, engine.RunSpec{Image: "alpine", Cmd: []string{"true"}})
	for name, err := range map[string]error{
		"Ping":         l.Ping(ctx),
		"CreateVolume": l.CreateVolume(ctx, "v"),
		"RemoveVolume": l.RemoveVolume(ctx, "v"),
		"Run":          runErr,
	} {
		if !errors.Is(err, engine.ErrUnreachable) || !strings.HasPrefix(err.Error(), "container engine unreachable: ") {
			t.Errorf("%s of an unreachable engine: %v, want container engine unreachable", name, err)
		}
	}
	if runs := l.Runs(); len(runs) != 0 {
		t.Fatalf("an unreachable engine recorded runs %+v", runs)
	}
	if vols := l.Volumes(); len(vols) != 0 {
		t.Fatalf("an unreachable engine created volumes %v", vols)
	}
	l.SetUnreachable(false)
	if err := l.Ping(ctx); err != nil {
		t.Fatalf("Ping after the engine answers again: %v", err)
	}
}

func TestLocal_RecordsEveryRunAsGiven(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	createVolume(t, l, "repo")
	specs := []engine.RunSpec{
		{
			Image:   "clone-image",
			Cmd:     []string{"sh", "-c", "echo $TOKEN_HEADER > /workspace/h"},
			Env:     map[string]string{"GIT_CONFIG_COUNT": "1", "TOKEN_HEADER": "/workspace"},
			Volumes: map[string]string{"repo": "/workspace"},
			Workdir: "/workspace",
		},
		{
			Image:   "health-image",
			Cmd:     []string{"sh", "-c", "test -f h"},
			Volumes: map[string]string{"repo": "/workspace"},
			Workdir: "/workspace",
		},
	}
	for _, s := range specs {
		if _, err := l.Run(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	runs := l.Runs()
	if len(runs) != len(specs) {
		t.Fatalf("%d runs recorded, want %d", len(runs), len(specs))
	}
	for i, s := range specs {
		r := runs[i]
		if r.Image != s.Image || !slices.Equal(r.Cmd, s.Cmd) || r.Workdir != s.Workdir ||
			fmt.Sprint(r.Env) != fmt.Sprint(s.Env) || fmt.Sprint(r.Volumes) != fmt.Sprint(s.Volumes) {
			t.Errorf("run %d recorded as %+v, want the spec as given %+v", i, r, s)
		}
		if r.ExitCode != 0 {
			t.Errorf("run %d exited %d", i, r.ExitCode)
		}
	}
	if runs[0].Env != nil {
		runs[0].Env["GIT_CONFIG_COUNT"] = "changed"
		if l.Runs()[0].Env["GIT_CONFIG_COUNT"] != "1" {
			t.Fatal("Runs returns the recorded environment itself, not a copy")
		}
	}
}

func TestLocal_Volumes(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	dir := createVolume(t, l, "one")
	createVolume(t, l, "two")
	if err := l.CreateVolume(ctx, "one"); err == nil {
		t.Fatal("creating a volume that exists succeeded")
	}
	if got := l.Volumes(); !slices.Equal(got, []string{"one", "two"}) {
		t.Fatalf("volumes %v, want [one two]", got)
	}
	if err := l.RemoveVolume(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the removed volume's directory remains (%v)", err)
	}
	if got := l.Volumes(); !slices.Equal(got, []string{"two"}) {
		t.Fatalf("volumes after the removal %v, want [two]", got)
	}
	if err := l.RemoveVolume(ctx, "one"); err == nil {
		t.Fatal("removing a volume that does not exist succeeded")
	}
	if _, err := l.Run(ctx, engine.RunSpec{Image: "alpine", Cmd: []string{"true"}, Volumes: map[string]string{"nope": "/x"}}); err == nil {
		t.Fatal("a run mounting a volume that does not exist succeeded")
	}
	two := l.VolumeDir("two")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(two); !os.IsNotExist(err) {
		t.Fatalf("Close left the volume directory %s (%v)", two, err)
	}
}

func TestLocal_ContextCancelEndsTheRun(t *testing.T) {
	l := newLocal(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := l.Run(ctx, engine.RunSpec{Image: "alpine", Cmd: []string{"sleep", "30"}})
	if err == nil {
		t.Fatal("a run whose context ended returned no error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("the run went on %v after its context ended", time.Since(start))
	}
	if n := l.Running(); n != 0 {
		t.Fatalf("%d processes still running", n)
	}
}

// startContainer starts a container named name with the volume vol mounted
// at /outpost.
func startContainer(t *testing.T, l *enginetest.Local, name, vol string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := l.EnsureVolume(ctx, vol); err != nil {
		t.Fatal(err)
	}
	id, err := l.Start(ctx, engine.ContainerSpec{Name: name, Image: "img", Volumes: map[string]string{vol: "/outpost"}, CPUs: 2, MemoryMB: 4096})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return id
}

// runExec runs one exec to its end and returns its exit code, standard
// output and standard error.
func runExec(t *testing.T, l *enginetest.Local, id string, spec engine.ExecSpec, stdin string) (int, string, string) {
	t.Helper()
	proc, err := l.Exec(context.Background(), id, spec)
	if err != nil {
		t.Fatalf("Exec %v: %v", spec.Cmd, err)
	}
	go func() {
		_, _ = io.WriteString(proc.Stdin(), stdin)
		_ = proc.Stdin().Close()
	}()
	var stderr []byte
	errDone := make(chan struct{})
	go func() {
		defer close(errDone)
		if proc.Stderr() != nil {
			stderr, _ = io.ReadAll(proc.Stderr())
		}
	}()
	stdout, _ := io.ReadAll(proc.Stdout())
	<-errDone
	code, err := proc.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return code, string(stdout), string(stderr)
}

func TestLocal_StartRecordsTheContainer(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	created, err := l.EnsureVolume(ctx, "outpost-task-1")
	if err != nil || !created {
		t.Fatalf("EnsureVolume of a new volume: %v, %v", created, err)
	}
	dir := l.VolumeDir("outpost-task-1")
	if err := os.WriteFile(filepath.Join(dir, "kept"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	created, err = l.EnsureVolume(ctx, "outpost-task-1")
	if err != nil || created {
		t.Fatalf("EnsureVolume of an existing volume: %v, %v, want it kept", created, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "kept")); err != nil || l.VolumeDir("outpost-task-1") != dir {
		t.Fatalf("the existing volume was not kept as it was (%v)", err)
	}
	id, err := l.Start(ctx, engine.ContainerSpec{Name: "outpost-task-1", Image: "registry.test/ws:1", Volumes: map[string]string{"outpost-task-1": "/outpost"}, CPUs: 2, MemoryMB: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, engine.ContainerSpec{Name: "outpost-task-1", Image: "registry.test/ws:1"}); err == nil {
		t.Fatal("a second container of the same name started")
	}
	if _, err := l.Start(ctx, engine.ContainerSpec{Name: "outpost-task-2", Image: "img", Volumes: map[string]string{"nope": "/outpost"}}); err == nil {
		t.Fatal("a container mounting a volume that does not exist started")
	}
	want := []enginetest.ContainerRecord{{ID: id, Name: "outpost-task-1", Image: "registry.test/ws:1",
		Volumes: map[string]string{"outpost-task-1": "/outpost"}, CPUs: 2, MemoryMB: 4096, Running: true}}
	if got := l.Containers(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("containers %+v, want %+v", got, want)
	}
}

func TestLocal_StartFailures(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	spec := engine.ContainerSpec{Name: "outpost-task-1", Image: "img"}
	l.FailPull("initializing source docker://img: manifest unknown")
	for range 2 {
		if _, err := l.Start(ctx, spec); err == nil || err.Error() != "initializing source docker://img: manifest unknown" {
			t.Fatalf("Start with a failing pull: %v, want the pull's message", err)
		}
	}
	l.Clear()
	l.FailStart("crun: cannot start")
	if _, err := l.Start(ctx, spec); err == nil || err.Error() != "crun: cannot start" {
		t.Fatalf("Start with a failing start: %v, want its message", err)
	}
	if len(l.Containers()) != 0 {
		t.Fatalf("failed starts recorded containers %+v", l.Containers())
	}
	l.Clear()
	if _, err := l.Start(ctx, spec); err != nil {
		t.Fatalf("Start after Clear: %v", err)
	}
	l.SetUnreachable(true)
	_, startErr := l.Start(ctx, engine.ContainerSpec{Name: "other", Image: "img"})
	_, ensureErr := l.EnsureVolume(ctx, "v")
	_, execErr := l.Exec(ctx, "any", engine.ExecSpec{Cmd: []string{"true"}})
	for name, err := range map[string]error{
		"Start": startErr, "EnsureVolume": ensureErr, "Exec": execErr, "Stop": l.Stop(ctx, "any"), "Remove": l.Remove(ctx, "any"),
	} {
		if !errors.Is(err, engine.ErrUnreachable) {
			t.Errorf("%s of an unreachable engine: %v, want ErrUnreachable", name, err)
		}
	}
}

func TestLocal_ExecRunsInTheContainer(t *testing.T) {
	l := newLocal(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "hello-tool"), []byte("#!/bin/sh\necho tool on path\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	l.PathDirs(bin)
	id := startContainer(t, l, "outpost-task-1", "outpost-task-1")
	dir := l.VolumeDir("outpost-task-1")
	if err := os.MkdirAll(filepath.Join(dir, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The preparation a start runs as root succeeds on the host.
	root := engine.ExecSpec{Cmd: []string{"sh", "-c", `[ "$(stat -c %u:%g /outpost)" = 1000:1000 ] || chown 1000:1000 /outpost`}, MergeStderr: true}
	if code, out, _ := runExec(t, l, id, root, ""); code != 0 {
		t.Fatalf("the root preparation exited %d: %s", code, out)
	}

	spec := engine.ExecSpec{
		Cmd:     []string{"sh", "-c", `mkdir -p "$HOME"; echo note > /outpost/home/note; pwd; echo "$HOME"; hello-tool; read line; echo "read $line"; echo oops >&2; exit 4`},
		Env:     map[string]string{"HOME": "/outpost/home", "PATH": "/usr/local/bin:/usr/bin:/bin"},
		Workdir: "/outpost/repo",
		User:    "1000:1000",
	}
	code, out, errOut := runExec(t, l, id, spec, "hello\n")
	if code != 4 {
		t.Fatalf("exit code %d, want 4 (output %q, %q)", code, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	real, _ := filepath.EvalSymlinks(filepath.Join(dir, "repo"))
	if len(lines) != 4 || (lines[0] != filepath.Join(dir, "repo") && lines[0] != real) || lines[1] != filepath.Join(dir, "home") ||
		lines[2] != "tool on path" || lines[3] != "read hello" {
		t.Fatalf("standard output %q, want the repository directory, the home, the tool on PathDirs and the line read", out)
	}
	if errOut != "oops\n" {
		t.Fatalf("standard error %q, want oops", errOut)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "home", "note")); err != nil || string(data) != "note\n" {
		t.Fatalf("the exec did not write into the volume: %q, %v", data, err)
	}

	code, out, _ = runExec(t, l, id, engine.ExecSpec{Cmd: []string{"sh", "-c", "echo out; echo err >&2"}, MergeStderr: true}, "")
	if code != 0 || out != "out\nerr\n" {
		t.Fatalf("a merged exec: %d %q, want both streams on standard output", code, out)
	}

	execs := l.Execs()
	if len(execs) != 3 {
		t.Fatalf("%d execs recorded, want 3", len(execs))
	}
	got := execs[1]
	if got.ContainerID != id || !slices.Equal(got.Cmd, spec.Cmd) || fmt.Sprint(got.Env) != fmt.Sprint(spec.Env) ||
		got.Workdir != spec.Workdir || got.User != spec.User {
		t.Fatalf("exec recorded as %+v, want the spec as given %+v", got, spec)
	}

	if _, err := l.Exec(context.Background(), "no-such-container", engine.ExecSpec{Cmd: []string{"true"}}); err == nil {
		t.Fatal("an exec in a container that does not exist started")
	}
}

func TestLocal_KillStopAndRemoveEndTheExecs(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	id := startContainer(t, l, "outpost-task-1", "outpost-task-1")
	other := startContainer(t, l, "outpost-task-2", "outpost-task-2")
	dir := l.VolumeDir("outpost-task-1")

	start := func(container string) engine.Proc {
		t.Helper()
		p, err := l.Exec(ctx, container, engine.ExecSpec{Cmd: []string{"sh", "-c", "sleep 30 & echo $! >> /outpost/children; echo started; sleep 30"}, MergeStderr: true})
		if err != nil {
			t.Fatal(err)
		}
		out := bufio.NewReader(p.Stdout())
		if line, err := out.ReadString('\n'); line != "started\n" {
			t.Fatalf("the exec wrote %q, %v", line, err)
		}
		go func() { _, _ = io.Copy(io.Discard, out) }()
		return p
	}
	killed := start(id)
	stopped := start(id)
	kept := start(other)
	waitRunning(t, l, 3)

	if err := killed.Kill(); err != nil {
		t.Fatal(err)
	}
	if code, _ := killed.Wait(); code != 137 {
		t.Fatalf("a killed exec exited %d, want 137", code)
	}
	waitRunning(t, l, 2)

	if err := l.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if code, _ := stopped.Wait(); code != 137 {
		t.Fatalf("an exec of a stopped container exited %d, want 137", code)
	}
	waitRunning(t, l, 1)
	if _, err := l.Exec(ctx, id, engine.ExecSpec{Cmd: []string{"true"}}); err == nil {
		t.Fatal("an exec started in a stopped container")
	}
	assertGone(t, dir)

	if err := l.Remove(ctx, other); err != nil {
		t.Fatal(err)
	}
	if code, _ := kept.Wait(); code != 137 {
		t.Fatalf("an exec of a removed container exited %d, want 137", code)
	}
	waitRunning(t, l, 0)
	if err := l.Remove(ctx, other); err != nil {
		t.Fatalf("removing a removed container: %v, want no error", err)
	}
	if err := l.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	for _, c := range l.Containers() {
		if c.Running || !c.Removed {
			t.Fatalf("container %+v, want it recorded stopped and removed", c)
		}
	}
	if l.VolumeDir("outpost-task-2") == "" {
		t.Fatal("removing a container removed its volume")
	}
	if _, err := l.Start(ctx, engine.ContainerSpec{Name: "outpost-task-2", Image: "img", Volumes: map[string]string{"outpost-task-2": "/outpost"}}); err != nil {
		t.Fatalf("a container of a removed one's name: %v", err)
	}
}

// waitRunning waits for l.Running() to be n.
func waitRunning(t *testing.T, l *enginetest.Local, n int) {
	t.Helper()
	for range 200 {
		if l.Running() == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d processes running, want %d", l.Running(), n)
}

// assertGone asserts that the background processes whose pids are listed
// in dir/children have ended.
func assertGone(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "children"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		gone := false
		for range 100 {
			if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
				gone = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !gone {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the background process %d of an ended exec is still alive", pid)
		}
	}
}
