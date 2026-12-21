//go:build podman

// The tests of this file need Podman and its API socket, found as
// `outpost serve` finds it: go test -tags podman ./internal/tasks/... with
// CONTAINER_HOST (or OUTPOST_ENGINE_SOCKET) naming the socket where it is
// not unix:///run/podman/podman.sock. Podman must be able to give a
// container a user namespace of its own (userns auto).
package tasks_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/intercept/intercepttest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// agentImage is an image of alpine with git and the fake agent as claude.
const agentImage = "localhost/outpost-test-agent"

// buildAgentImage builds agentImage: alpine with git, and the fake agent,
// built statically for Linux, as /usr/local/bin/claude.
func buildAgentImage(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "claude"),
		"github.com/agent-fox-dev/outpost/internal/agent/agenttest/fakeagent")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the fake agent for Linux: %v\n%s", err, out)
	}
	image := exec.Command("podman", "build", "-q", "-t", agentImage, "-f", "-", dir)
	image.Stdin = strings.NewReader("FROM docker.io/library/alpine:3.21\n" +
		"RUN apk add --no-cache git curl\n" +
		"COPY claude /usr/local/bin/claude\n" +
		"COPY claude /usr/local/bin/codex\n")
	if out, err := image.CombinedOutput(); err != nil {
		t.Fatalf("podman build: %v\n%s", err, out)
	}
}

// reachableAddress is a non-loopback IPv4 address of the host, which both
// this process and the containers reach.
func reachableAddress(t *testing.T) string {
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

// podman runs the podman command and answers its output, failing the test
// when it fails.
func podman(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("podman", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("podman %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// removeTaskContainer removes the container and the volume of task 1 that
// an earlier run may have left.
func removeTaskContainer() {
	_ = exec.Command("podman", "rm", "-f", "-t", "0", containerName(1)).Run()
	_ = exec.Command("podman", "volume", "rm", "-f", containerName(1)).Run()
}

// waitOnPodman waits until task 1 is in the state, failing the test after
// two minutes or when the task fails instead.
func (f *fixture) waitOnPodman(t *testing.T, state string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		v := f.get(t, f.memberKey, 1)
		if v.State == state {
			return
		}
		if v.State == "failed" {
			t.Fatalf("task 1 failed: %s", f.stored(t, 1, "failure"))
		}
		if time.Now().After(deadline) {
			t.Fatalf("task 1 is %q after two minutes, want %q", v.State, state)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestPodman_TaskRunsInItsContainer(t *testing.T) {
	t.Parallel()
	buildAgentImage(t)
	removeTaskContainer()
	t.Cleanup(removeTaskContainer)

	repo := gitrepo.New(t)
	addr := reachableAddress(t)
	srv := gitrepo.ServeHTTP(t, addr+":0", repo)
	u := intercepttest.NewUpstream(t, "api.openai.com")
	f := &fixture{s: servertest.New(t, servertest.WithEngine(engine.NewPodman(engine.ResolveSocket("", os.Getenv))),
		servertest.WithUpstream(u), servertest.WithOptions(func(o *server.Options) { o.EgressAddr = addr + ":0" }))}
	// The containers reach the server, and its egress proxy, at the
	// host's reachable address.
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(f.s.URL, "http://"))
	f.s.Tasks().SetSessionURL(func() string { return "http://" + net.JoinHostPort(addr, port) })
	f.adminID, f.adminKey = f.s.AdminKey(t)
	f.memberID, f.memberKey = f.s.MakeMember(t, "mia")
	f.s.ConnectAccount(t, f.memberKey, "codex", "api_key", "mine")
	f.register(t, map[string]any{
		"name": "web", "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": agentImage,
	})

	// A Codex task in full mode, which installs no guard, curls a bound
	// host with only the session's variables.
	created := f.create(t, f.memberKey, taskBody("web", `tool curl -s https://api.openai.com/v1/ping -H "Authorization: Bearer $OPENAI_API_KEY"`,
		map[string]any{"agent": "codex", "model": "gpt-5", "mode": "full"}))
	if created.Number != 1 {
		t.Fatalf("the task is number %d, want 1", created.Number)
	}
	f.waitOnPodman(t, "idle")
	answered := false
	for _, e := range ofKind(f.transcript(t, f.memberKey, 1), "tool") {
		answered = answered || strings.Contains(fmt.Sprint(e.Data["output"]), "upstream api.openai.com")
	}
	if !answered {
		t.Fatalf("the tool's output holds no answer of the upstream: %+v", f.transcript(t, f.memberKey, 1))
	}
	if got := u.Requests("api.openai.com"); len(got) != 1 || got[0].Header.Get("Authorization") != "Bearer "+servertest.AccountCredential("mine") {
		t.Fatalf("api.openai.com received %+v, want the account's key", got)
	}

	var inspected []struct {
		HostConfig struct {
			CpuPeriod  int64  `json:"CpuPeriod"`
			CpuQuota   int64  `json:"CpuQuota"`
			Memory     int64  `json:"Memory"`
			UsernsMode string `json:"UsernsMode"`
			Privileged bool   `json:"Privileged"`
			CapAdd     []string
		} `json:"HostConfig"`
		Mounts []struct {
			Type        string `json:"Type"`
			Name        string `json:"Name"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
	}
	if err := json.Unmarshal([]byte(podman(t, "inspect", containerName(1))), &inspected); err != nil || len(inspected) != 1 {
		t.Fatalf("podman inspect: %v", err)
	}
	c := inspected[0]
	if c.HostConfig.CpuPeriod != 100000 || c.HostConfig.CpuQuota != 200000 || c.HostConfig.Memory != 4096<<20 {
		t.Fatalf("the container's limits are period %d, quota %d, memory %d; want 100000, 200000 (2 CPUs) and 4096 MiB",
			c.HostConfig.CpuPeriod, c.HostConfig.CpuQuota, c.HostConfig.Memory)
	}
	// Podman shows a user namespace of userns auto as private; the map says
	// that root inside is an unprivileged user on the host.
	if c.HostConfig.UsernsMode != "private" || c.HostConfig.Privileged || len(c.HostConfig.CapAdd) != 0 {
		t.Fatalf("the container runs with userns %q, privileged %v and added capabilities %v; want private, false and none",
			c.HostConfig.UsernsMode, c.HostConfig.Privileged, c.HostConfig.CapAdd)
	}
	uidMap := strings.Fields(podman(t, "exec", containerName(1), "cat", "/proc/1/uid_map"))
	if len(uidMap) != 3 || uidMap[0] != "0" || uidMap[1] == "0" {
		t.Fatalf("the container's uid map is %v, want root inside mapped to an unprivileged host uid", uidMap)
	}
	if len(c.Mounts) != 1 || c.Mounts[0].Type != "volume" || c.Mounts[0].Name != containerName(1) || c.Mounts[0].Destination != "/outpost" {
		t.Fatalf("the container mounts %+v, want only the volume %s at /outpost", c.Mounts, containerName(1))
	}

	if uid := strings.TrimSpace(podman(t, "exec", "--user", "1000:1000", containerName(1), "id", "-u")); uid != "1000" {
		t.Fatalf("id -u as 1000:1000 printed %q", uid)
	}
	var record agenttest.Record
	if err := json.Unmarshal([]byte(podman(t, "exec", containerName(1), "cat", "/outpost/home/"+agenttest.RecordFile)), &record); err != nil || len(record.Runs) == 0 {
		t.Fatalf("reading the fake agent's record: %v", err)
	}
	if run := record.Runs[len(record.Runs)-1]; run.UID != 1000 || run.Cwd != "/outpost/repo" {
		t.Fatalf("the agent ran as uid %d in %s, want 1000 in /outpost/repo", run.UID, run.Cwd)
	}

	// A second container of the task, whose user namespace maps other host
	// ids, still lets uid 1000 write the volume.
	ctx := context.Background()
	if err := f.s.Engine().Remove(ctx, f.stored(t, 1, "container_id")); err != nil {
		t.Fatalf("removing the task's container: %v", err)
	}
	if err := f.s.Tasks().Start(ctx, 1); err != nil {
		t.Fatalf("starting the task again: %v", err)
	}
	f.waitOnPodman(t, "idle")
	if r := f.send(t, 1, map[string]any{"text": "again"}); r.Status != http.StatusCreated {
		t.Fatalf("sending a message: status %d: %s", r.Status, r.Body)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for !hasAgentText(f.transcript(t, f.memberKey, 1), "echo: again") {
		if time.Now().After(deadline) {
			t.Fatalf("the agent did not answer again: %+v", f.transcript(t, f.memberKey, 1))
		}
		time.Sleep(200 * time.Millisecond)
	}
	podman(t, "exec", "--user", "1000:1000", containerName(1), "touch", "/outpost/repo/x")
}
