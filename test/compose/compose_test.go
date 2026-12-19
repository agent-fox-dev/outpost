//go:build podman

// Package compose tests the podman compose install. It needs Podman, with a
// running machine where Podman runs in one, and podman-compose:
// go test -tags podman ./test/compose/...
package compose

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

var adminTokenPattern = regexp.MustCompile(`ak_admin_[0-9a-f]{64}`)

const baseURL = "http://localhost:8080"

type project struct {
	t    *testing.T
	name string
	dir  string
}

func (p *project) command(args ...string) *exec.Cmd {
	cmd := exec.Command("podman", append([]string{"compose", "-p", p.name}, args...)...)
	cmd.Dir = p.dir
	cmd.Env = append(os.Environ(),
		"OUTPOST_ADMIN_EMAIL=admin@example.com", "OUTPOST_TEAM_NAME=team",
		// podman compose names the provider it runs on stderr otherwise.
		"PODMAN_COMPOSE_WARNING_LOGS=false")
	return cmd
}

// compose runs podman compose and returns its stdout and stderr together, as
// the container's log comes on both.
func (p *project) compose(args ...string) string {
	p.t.Helper()
	out, err := p.command(args...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("podman compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// output runs podman compose and returns its stdout alone.
func (p *project) output(args ...string) string {
	p.t.Helper()
	var stderr strings.Builder
	cmd := p.command(args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		p.t.Fatalf("podman compose %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out)
}

// logs is the whole log of the service's current container: a restart keeps
// the container and its log, down and up make a new one.
func (p *project) logs() string {
	p.t.Helper()
	return p.compose("logs", "--no-log-prefix")
}

func waitHealthy(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatal("GET /healthz did not answer 200 within 120 s")
}

func teamStatus(t *testing.T, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/team", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestCompose_UpRestartKeepsTeam(t *testing.T) {
	p := &project{t: t, name: fmt.Sprintf("outposttest%d", time.Now().UnixNano()), dir: checkout(t)}
	t.Cleanup(func() {
		_ = p.command("down", "-v", "--rmi", "local").Run()
	})

	p.compose("up", "-d", "--build")
	waitHealthy(t)
	first := p.logs()
	tokens := adminTokenPattern.FindAllString(first, -1)
	if len(tokens) != 1 {
		t.Fatalf("the first start logged %d admin tokens, want 1:\n%s", len(tokens), first)
	}
	token := tokens[0]
	if got := teamStatus(t, token); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after the first start: status %d", got)
	}

	p.compose("restart")
	waitHealthy(t)
	second := p.logs()
	if got := teamStatus(t, token); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after the restart: status %d", got)
	}

	// The restarted container's log holds the first start's token and no
	// other.
	if again := adminTokenPattern.FindAllString(second, -1); len(again) != 1 || again[0] != token {
		t.Fatalf("after the restart the log holds admin tokens %d, want only the first start's:\n%s", len(again), second)
	}

	p.compose("down")
	p.compose("up", "-d")
	waitHealthy(t)
	third := p.logs()
	if got := teamStatus(t, token); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after down and up: status %d", got)
	}
	if adminTokenPattern.MatchString(third) {
		t.Fatalf("the start after down and up logged an admin token:\n%s", third)
	}

	// The server reaches the host's Podman through the mounted socket: its
	// ping at start, which runs beside the start for at most 5 s, logs no
	// warning.
	time.Sleep(6 * time.Second)
	if log := p.logs(); strings.Contains(log, "container engine unreachable") {
		t.Fatalf("the server did not reach the container engine through the mounted socket:\n%s", log)
	}

	volume := p.name + "_outpost-data"
	if out, err := exec.Command("podman", "volume", "inspect", volume).CombinedOutput(); err != nil {
		t.Fatalf("podman volume inspect %s: %v\n%s", volume, err, out)
	}
	id := strings.TrimSpace(p.output("ps", "-q"))
	out, err := exec.Command("podman", "inspect", "--format", "{{json .Mounts}}", id).Output()
	if err != nil {
		t.Fatalf("podman inspect %s: %v", id, err)
	}
	var mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Destination string `json:"Destination"`
	}
	if err := json.Unmarshal(out, &mounts); err != nil {
		t.Fatal(err)
	}
	mounted := false
	for _, m := range mounts {
		mounted = mounted || (m.Type == "volume" && m.Name == volume && m.Destination == "/data")
	}
	if !mounted {
		t.Fatalf("the container does not mount volume %s on /data: %s", volume, out)
	}
}
