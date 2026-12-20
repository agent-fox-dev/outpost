package compose

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

var adminToken = regexp.MustCompile(`ak_admin_[0-9a-f]{64}`)

// checkout is the repository root, which holds compose.yaml and the
// Containerfile.
func checkout(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

type composeService struct {
	Build struct {
		Context    string `yaml:"context"`
		Dockerfile string `yaml:"dockerfile"`
	} `yaml:"build"`
	Ports       []string          `yaml:"ports"`
	Volumes     []string          `yaml:"volumes"`
	Environment map[string]string `yaml:"environment"`
	Restart     string            `yaml:"restart"`
	User        string            `yaml:"user"`
	SecurityOpt []string          `yaml:"security_opt"`
	Networks    []string          `yaml:"networks"`
}

// engineSocketMount is where compose mounts the host's Podman socket: the
// socket OUTPOST_PODMAN_SOCKET names, by default the rootful one, on the
// path the server reaches by default.
const engineSocketMount = "/run/podman/podman.sock"

// image is what the Containerfile's final stage runs: its environment and its
// command line.
type image struct {
	env  map[string]string
	argv []string
}

var (
	envLine    = regexp.MustCompile(`(?m)^ENV (.+)$`)
	execLine   = regexp.MustCompile(`(?m)^(ENTRYPOINT|CMD) (\[.*\])$`)
	composeVar = regexp.MustCompile(`\$\{([A-Z0-9_]+)(?::-([^}]*))?\}`)
)

func readImage(t *testing.T, containerfile []byte) image {
	t.Helper()
	img := image{env: map[string]string{}}
	for _, m := range envLine.FindAllSubmatch(containerfile, -1) {
		for _, kv := range strings.Fields(string(m[1])) {
			if k, v, ok := strings.Cut(kv, "="); ok {
				img.env[k] = v
			}
		}
	}
	var entrypoint, cmd []string
	for _, m := range execLine.FindAllSubmatch(containerfile, -1) {
		var argv []string
		if err := json.Unmarshal(m[2], &argv); err != nil {
			t.Fatalf("the Containerfile's %s is not an exec form: %v", m[1], err)
		}
		if string(m[1]) == "ENTRYPOINT" {
			entrypoint = argv
		} else {
			cmd = argv
		}
	}
	img.argv = append(entrypoint, cmd...)
	return img
}

// expand evaluates compose's ${VAR} and ${VAR:-default} against vars.
func expand(s string, vars map[string]string) string {
	return composeVar.ReplaceAllStringFunc(s, func(m string) string {
		p := composeVar.FindStringSubmatch(m)
		if v := vars[p[1]]; v != "" {
			return v
		}
		return p[2]
	})
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// runContainer runs the image's command line as the container would, with
// the image's environment, /data mapped to dataDir, and the service's
// environment, until the server listens; it returns the server's URL and
// a function that stops it and returns its stdout.
func runContainer(t *testing.T, bin string, img image, dataDir string, env map[string]string) (string, func() string) {
	t.Helper()
	if len(img.argv) == 0 || img.argv[0] != "outpost" {
		t.Fatalf("the image runs %v, not outpost", img.argv)
	}
	cmd := exec.Command(bin, img.argv[1:]...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "XDG_") && !strings.HasPrefix(kv, "OUTPOST_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	for k, v := range img.env {
		cmd.Env = append(cmd.Env, k+"="+strings.Replace(v, "/data", dataDir, 1))
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr lockedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	stop := func() string {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		return stdout.String()
	}
	t.Cleanup(func() { stop() })
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		sc := bufio.NewScanner(strings.NewReader(stderr.String()))
		for sc.Scan() {
			var entry struct {
				Msg  string `json:"msg"`
				Addr string `json:"addr"`
			}
			if json.Unmarshal(sc.Bytes(), &entry) == nil && entry.Msg == "server listening" {
				return "http://" + entry.Addr, stop
			}
		}
		select {
		case <-exited:
			t.Fatalf("the container's command exited before listening:\n%s", stderr.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("the container's command did not listen:\n%s", stderr.String())
	return "", nil
}

func status(t *testing.T, url, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// TestComposeFile_DeclaresTheInstall checks the compose install without
// Podman: compose.yaml builds the image from the Containerfile, mounts the named
// volume on /data, publishes 8080, passes the bootstrap variables and
// restarts unless stopped; and the image's own command line, run with the
// image's environment and the service's, bootstraps the team once, printing
// one admin token, and keeps it across a restart on the same /data.
func TestComposeFile_DeclaresTheInstall(t *testing.T) {
	root := checkout(t)
	raw, err := os.ReadFile(filepath.Join(root, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]composeService `yaml:"services"`
		Volumes  map[string]any            `yaml:"volumes"`
		Networks map[string]struct {
			Name string `yaml:"name"`
		} `yaml:"networks"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("compose.yaml: %v", err)
	}
	// Task containers join the network outpost, on which the server
	// reaches their services: compose declares it by that name and joins
	// the outpost service to it.
	if net, ok := file.Networks["outpost"]; !ok || net.Name != "outpost" {
		t.Errorf("compose.yaml declares the networks %+v, want outpost named outpost", file.Networks)
	}
	if svc := file.Services["outpost"]; !slices.Contains(svc.Networks, "outpost") {
		t.Errorf("the outpost service joins the networks %v, want outpost", svc.Networks)
	}
	svc, ok := file.Services["outpost"]
	if !ok {
		t.Fatal("compose.yaml has no outpost service")
	}
	if svc.Build.Context != "." || svc.Build.Dockerfile != "Containerfile" {
		t.Errorf("the outpost service is built from %+v, want the checkout's Containerfile", svc.Build)
	}
	if !slices.ContainsFunc(svc.Ports, func(p string) bool { return strings.HasSuffix(p, "8080:8080") }) {
		t.Errorf("ports %v do not publish 8080", svc.Ports)
	}
	if !slices.Contains(svc.Volumes, "outpost-data:/data") {
		t.Errorf("volumes %v do not mount outpost-data on /data", svc.Volumes)
	}
	if _, ok := file.Volumes["outpost-data"]; !ok {
		t.Error("the named volume outpost-data is not declared")
	}
	if svc.Restart != "unless-stopped" {
		t.Errorf("restart %q, want unless-stopped", svc.Restart)
	}
	// The server runs its health checks on the host's Podman: compose
	// mounts its socket, which holding is root on that engine whatever the
	// uid, so the service runs as uid 0 (the invoking user on rootless
	// Podman) without SELinux labels in the way.
	for vars, want := range map[string]string{
		"":                      "/run/podman/podman.sock:" + engineSocketMount,
		"/run/user/1000/p.sock": "/run/user/1000/p.sock:" + engineSocketMount,
	} {
		mounted := slices.ContainsFunc(svc.Volumes, func(v string) bool {
			return expand(v, map[string]string{"OUTPOST_PODMAN_SOCKET": vars}) == want
		})
		if !mounted {
			t.Errorf("volumes %v do not mount %s with OUTPOST_PODMAN_SOCKET=%q", svc.Volumes, want, vars)
		}
	}
	if svc.User != "0:0" {
		t.Errorf("the outpost service runs as user %q, want \"0:0\"", svc.User)
	}
	if !slices.Contains(svc.SecurityOpt, "label=disable") {
		t.Errorf("security_opt %v does not hold label=disable", svc.SecurityOpt)
	}

	containerfile, err := os.ReadFile(filepath.Join(root, "Containerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`CGO_ENABLED=0 go build`),
		regexp.MustCompile(`(?m)^USER [^r0\s]\S*`),
		regexp.MustCompile(`(?m)^EXPOSE 8080`),
	} {
		if !want.Match(containerfile) {
			t.Errorf("the Containerfile does not match %s", want)
		}
	}
	// git is in the image the server runs in: it reaches plain Git hubs
	// with git ls-remote.
	stages := regexp.MustCompile(`(?m)^FROM `).Split(string(containerfile), -1)
	if runtime := stages[len(stages)-1]; !regexp.MustCompile(`(?m)^RUN apk add --no-cache git\b`).MatchString(runtime) {
		t.Errorf("the Containerfile's runtime stage does not install git:\n%s", runtime)
	}
	img := readImage(t, containerfile)
	if img.env["XDG_CONFIG_HOME"] != "/data/config" || img.env["XDG_DATA_HOME"] != "/data/data" {
		t.Fatalf("the image's XDG directories are %q and %q, want /data/config and /data/data", img.env["XDG_CONFIG_HOME"], img.env["XDG_DATA_HOME"])
	}

	// The operator's environment, as compose passes it into the container.
	env := map[string]string{}
	for k, v := range svc.Environment {
		env[k] = expand(v, map[string]string{"OUTPOST_ADMIN_EMAIL": "admin@example.com"})
	}
	if env["OUTPOST_ADMIN_EMAIL"] != "admin@example.com" {
		t.Fatalf("compose passes OUTPOST_ADMIN_EMAIL as %q", env["OUTPOST_ADMIN_EMAIL"])
	}

	bin := filepath.Join(t.TempDir(), "outpost")
	build := exec.Command("go", "build", "-o", bin, "./cmd/outpost")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building outpost: %v\n%s", err, out)
	}
	// /data as the volume holds it; the image ships no config.toml, and the
	// one written here only moves the port off 8080 for the test host.
	data := t.TempDir()
	for _, dir := range []string{"config", "data"} {
		if err := os.MkdirAll(filepath.Join(data, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(data, "config", "config.toml"), []byte("[server]\nport = 0\nbind = \"127.0.0.1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	url, stop := runContainer(t, bin, img, data, env)
	if got := status(t, url+"/healthz", ""); got != http.StatusOK {
		t.Fatalf("GET /healthz: status %d", got)
	}
	tokens := adminToken.FindAllString(stop(), -1)
	if len(tokens) != 1 {
		t.Fatalf("the first start printed %d admin tokens, want 1", len(tokens))
	}

	url, stop = runContainer(t, bin, img, data, env)
	if got := status(t, url+"/api/v1/team", tokens[0]); got != http.StatusOK {
		t.Fatalf("GET /api/v1/team after the restart: status %d", got)
	}
	if again := adminToken.FindAllString(stop(), -1); len(again) != 0 {
		t.Fatal("the restart printed another admin token")
	}
}
