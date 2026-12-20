//go:build podman

// The tests of this file need Podman and its API socket, found as
// `outpost serve` finds it: go test -tags podman ./internal/engine/...
// with CONTAINER_HOST (or OUTPOST_ENGINE_SOCKET) naming the socket where it
// is not unix:///run/podman/podman.sock.
package engine_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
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

// leftOverContainers lists the containers of Outpost's runs of the image
// that remain. Runs of other images are left out: the tests of other
// packages, which go test runs beside these, run containers of their own
// images on the same engine.
func leftOverContainers(t *testing.T, image string) string {
	t.Helper()
	out, err := exec.Command("podman", "ps", "-a", "--filter", "label=dev.outpost.run", "--format", "{{.Image}}\t{{.ID}} {{.Command}}").CombinedOutput()
	if err != nil {
		t.Fatalf("podman ps: %v\n%s", err, out)
	}
	var left []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		ran, container, ok := strings.Cut(line, "\t")
		if ok && strings.TrimSuffix(ran, ":latest") == strings.TrimSuffix(image, ":latest") {
			left = append(left, container)
		}
	}
	return strings.Join(left, "\n")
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
	if left := leftOverContainers(t, podmanImage); left != "" {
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
	if left := leftOverContainers(t, podmanImage); left != "" {
		t.Fatalf("the timed-out container remains:\n%s", left)
	}
}

// gitImage is an image of alpine with git, which a workspace's image must
// hold.
const gitImage = "localhost/outpost-test-git"

// buildGitImage builds gitImage from alpine with git installed.
func buildGitImage(t *testing.T) {
	t.Helper()
	build := exec.Command("podman", "build", "-q", "-t", gitImage, "-f", "-", t.TempDir())
	build.Stdin = strings.NewReader("FROM " + podmanImage + "\nRUN apk add --no-cache git\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("podman build: %v\n%s", err, out)
	}
}

// hostAddress is a non-loopback IPv4 address of the host, which both this
// process and the containers reach.
func hostAddress(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	t.Fatal("the host has no non-loopback IPv4 address")
	return ""
}

// leftOverVolumes lists the volumes of Outpost's health checks that remain.
func leftOverVolumes(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("podman", "volume", "ls", "--format", "{{.Name}}").CombinedOutput()
	if err != nil {
		t.Fatalf("podman volume ls: %v\n%s", err, out)
	}
	var left []string
	for _, name := range strings.Fields(string(out)) {
		if strings.HasPrefix(name, "outpost-health-") {
			left = append(left, name)
		}
	}
	return strings.Join(left, " ")
}

func TestPodman_HealthCheckRegistersAWorkspace(t *testing.T) {
	buildGitImage(t)
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, hostAddress(t)+":0", repo)
	s := servertest.New(t, servertest.WithEngine(engine.NewPodman(engine.ResolveSocket("", os.Getenv))))
	_, adminKey := s.AdminKey(t)
	volumesBefore := leftOverVolumes(t)

	r := s.Do(t, http.MethodPost, "/api/v1/workspaces", adminKey, map[string]any{
		"name": "site", "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": gitImage,
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering on Podman: status %d: %s", r.Status, r.Body)
	}
	if left := leftOverContainers(t, gitImage); left != "" {
		t.Fatalf("containers of the check remain:\n%s", left)
	}
	// The health checks of other packages' tests, which go test runs
	// beside these on the same engine, make volumes of the same prefix
	// that live a few seconds: a volume of this check's would stay.
	deadline := time.Now().Add(15 * time.Second)
	for {
		left := newVolumes(volumesBefore, leftOverVolumes(t))
		if left == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("volumes of the check remain: %s (before: %s)", left, volumesBefore)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// newVolumes lists the volumes of now that before does not hold.
func newVolumes(before, now string) string {
	var added []string
	for _, name := range strings.Fields(now) {
		if !slices.Contains(strings.Fields(before), name) {
			added = append(added, name)
		}
	}
	return strings.Join(added, " ")
}

func TestPodman_ExecKillEndsTheExecAndItsChildren(t *testing.T) {
	p := realPodman(t)
	ctx := context.Background()
	id, err := p.Start(ctx, engine.ContainerSpec{Name: fmt.Sprintf("outpost-test-kill-%d", time.Now().UnixNano()), Image: podmanImage})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove(context.Background(), id) })

	proc, err := p.Exec(ctx, id, engine.ExecSpec{Cmd: []string{"sh", "-c", "sleep 300 & echo started; wait"}, User: "1000:1000"})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, proc.Stderr()) }()
	out := bufio.NewReader(proc.Stdout())
	if line, err := out.ReadString('\n'); err != nil || line != "started\n" {
		t.Fatalf("the exec's first output %q, %v", line, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		_, _ = io.Copy(io.Discard, out)
		_, _ = proc.Wait()
	}()
	select {
	case <-waited:
	case <-time.After(30 * time.Second):
		t.Fatal("the exec still runs 30 s after Kill")
	}

	// A killed child stays a zombie: the container's first process, which
	// inherits it, reaps nothing.
	ps, err := p.Exec(ctx, id, engine.ExecSpec{Cmd: []string{"ps", "-o", "stat,args"}, MergeStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = ps.Stdin().Close()
	listed, _ := io.ReadAll(ps.Stdout())
	if _, err := ps.Wait(); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(listed), "\n") {
		if strings.Contains(line, "sleep 300") && !strings.HasPrefix(line, "Z") {
			t.Fatalf("the exec's child outlived Kill:\n%s", listed)
		}
	}
}

// A container started on a task network is reached at its address on it.
func TestPodman_AddressOnTaskNetwork(t *testing.T) {
	p := realPodman(t)
	ctx := context.Background()
	network := fmt.Sprintf("outpost-test-net-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = exec.Command("podman", "network", "rm", "-f", network).Run() })
	id, err := p.Start(ctx, engine.ContainerSpec{Name: fmt.Sprintf("outpost-test-addr-%d", time.Now().UnixNano()), Image: podmanImage, Network: network})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove(context.Background(), id) })

	got, err := p.Address(ctx, id, 8080)
	if err != nil {
		t.Fatalf("Address: %v", err)
	}
	out, err := exec.Command("podman", "inspect", "-f", fmt.Sprintf(`{{(index .NetworkSettings.Networks %q).IPAddress}}`, network), id).Output()
	if err != nil {
		t.Fatalf("podman inspect: %v", err)
	}
	ip := strings.TrimSpace(string(out))
	if ip == "" || got != net.JoinHostPort(ip, "8080") {
		t.Fatalf("Address answered %q, want %s:8080 on %s", got, ip, network)
	}
}

// A terminal exec is resized while it runs.
func TestPodman_ExecTTYResize(t *testing.T) {
	p := realPodman(t)
	ctx := context.Background()
	id, err := p.Start(ctx, engine.ContainerSpec{Name: fmt.Sprintf("outpost-test-tty-%d", time.Now().UnixNano()), Image: podmanImage})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove(context.Background(), id) })

	proc, err := p.Exec(ctx, id, engine.ExecSpec{Cmd: []string{"sh", "-c", "sleep 1; stty size"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Resize(120, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	out, _ := io.ReadAll(proc.Stdout())
	if _, err := proc.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "40 120" {
		t.Fatalf("stty size answered %q, want 40 120", got)
	}
}
