package enginetest_test

import (
	"context"
	"errors"
	"fmt"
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
