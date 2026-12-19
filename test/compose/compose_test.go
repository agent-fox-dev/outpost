//go:build docker

// Package compose tests the docker compose install. It needs Docker Engine
// and Docker Compose: go test -tags docker ./test/compose/...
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

func (p *project) compose(args ...string) string {
	p.t.Helper()
	cmd := exec.Command("docker", append([]string{"compose", "-p", p.name}, args...)...)
	cmd.Dir = p.dir
	cmd.Env = append(os.Environ(), "OUTPOST_ADMIN_EMAIL=admin@example.com", "OUTPOST_TEAM_NAME=team")
	out, err := cmd.CombinedOutput()
	if err != nil {
		p.t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func (p *project) logsSince(since string) string {
	p.t.Helper()
	args := []string{"logs", "--no-log-prefix"}
	if since != "" {
		args = append(args, "--since", since)
	}
	return p.compose(args...)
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
		cmd := exec.Command("docker", "compose", "-p", p.name, "down", "-v")
		cmd.Dir = p.dir
		_ = cmd.Run()
	})

	p.compose("up", "-d", "--build")
	waitHealthy(t)
	first := p.logsSince("")
	tokens := adminTokenPattern.FindAllString(first, -1)
	if len(tokens) != 1 {
		t.Fatalf("the first start logged %d admin tokens, want 1:\n%s", len(tokens), first)
	}
	token := tokens[0]
	if got := teamStatus(t, token); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after the first start: status %d", got)
	}

	t1 := time.Now().UTC().Format(time.RFC3339)
	p.compose("restart")
	waitHealthy(t)
	second := p.logsSince(t1)
	if got := teamStatus(t, token); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after the restart: status %d", got)
	}

	t2 := time.Now().UTC().Format(time.RFC3339)
	p.compose("down")
	p.compose("up", "-d")
	waitHealthy(t)
	third := p.logsSince(t2)
	if got := teamStatus(t, token); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after down and up: status %d", got)
	}
	if adminTokenPattern.MatchString(second) || adminTokenPattern.MatchString(third) {
		t.Fatal("a later start logged another admin token")
	}

	volume := p.name + "_outpost-data"
	if out, err := exec.Command("docker", "volume", "inspect", volume).CombinedOutput(); err != nil {
		t.Fatalf("docker volume inspect %s: %v\n%s", volume, err, out)
	}
	id := strings.TrimSpace(p.compose("ps", "-q", "outpost"))
	out, err := exec.Command("docker", "inspect", "--format", "{{json .Mounts}}", id).Output()
	if err != nil {
		t.Fatalf("docker inspect: %v", err)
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
