//go:build podman

// The tests of this file need Podman and its API socket, found as
// `outpost serve` finds it: go test -tags podman ./internal/engine/...
// with CONTAINER_HOST (or OUTPOST_ENGINE_SOCKET) naming the socket where it
// is not unix:///run/podman/podman.sock.
package engine_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

const podmanImage = "docker.io/library/alpine:3.21"

func realPodman(t *testing.T) *engine.Podman {
	t.Helper()
	socket := engine.ResolveSocket("", os.Getenv)
	p := engine.NewPodman(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Ping(ctx); err != nil {
		t.Fatalf("Podman at %s: %v", socket, err)
	}
	return p
}

// leftOverContainers lists the containers of Outpost's runs that remain.
func leftOverContainers(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("podman", "ps", "-a", "--filter", "label=dev.outpost.run", "--format", "{{.ID}} {{.Command}}").CombinedOutput()
	if err != nil {
		t.Fatalf("podman ps: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPodman_RunsContainersOnAVolume(t *testing.T) {
	p := realPodman(t)
	ctx := context.Background()
	volume := fmt.Sprintf("outpost-test-%d", time.Now().UnixNano())
	if err := p.CreateVolume(ctx, volume); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.RemoveVolume(context.Background(), volume) })

	res, err := p.Run(ctx, engine.RunSpec{
		Image:    podmanImage,
		Cmd:      []string{"sh", "-c", `echo "$GREETING" > /workspace/greeting; pwd; echo to-stderr >&2; cat /sys/fs/cgroup/memory.max; exit 3`},
		Env:      map[string]string{"GREETING": "hello"},
		Volumes:  map[string]string{volume: "/workspace"},
		Workdir:  "/workspace",
		Timeout:  60 * time.Second,
		CPUs:     1,
		MemoryMB: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.TimedOut {
		t.Fatalf("result %+v, want exit code 3", res)
	}
	if want := "/workspace\nto-stderr\n67108864\n"; res.Output != want {
		t.Fatalf("output %q, want %q", res.Output, want)
	}

	res, err = p.Run(ctx, engine.RunSpec{
		Image:   podmanImage,
		Cmd:     []string{"cat", "greeting"},
		Volumes: map[string]string{volume: "/workspace"},
		Workdir: "/workspace",
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || res.Output != "hello\n" {
		t.Fatalf("the second container read %+v from the volume, want hello", res)
	}
	if left := leftOverContainers(t); left != "" {
		t.Fatalf("containers remain after their runs:\n%s", left)
	}
	if err := p.RemoveVolume(ctx, volume); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "volume", "exists", volume).CombinedOutput(); err == nil {
		t.Fatalf("the volume %s remains after RemoveVolume\n%s", volume, out)
	}
}

func TestPodman_TimeoutKillsAndRemovesTheContainer(t *testing.T) {
	p := realPodman(t)
	start := time.Now()
	res, err := p.Run(context.Background(), engine.RunSpec{
		Image:   podmanImage,
		Cmd:     []string{"sh", "-c", "echo started; sleep 60"},
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Fatalf("result %+v, want TimedOut", res)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the run took %v for a 2 s timeout", took)
	}
	if left := leftOverContainers(t); left != "" {
		t.Fatalf("the timed-out container remains:\n%s", left)
	}
}
