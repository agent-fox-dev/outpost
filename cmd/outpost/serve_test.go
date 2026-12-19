package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/txsvc/apikit"
)

// outpostBin is the binary TestMain builds once for every test of this package.
var outpostBin string

var adminTokenPattern = regexp.MustCompile(`ak_admin_[0-9a-f]{64}`)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "outpost-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	outpostBin = filepath.Join(dir, "outpost")
	build := exec.Command("go", "build", "-o", outpostBin, ".")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building outpost:", err)
		os.Exit(2)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// installDirs are the XDG configuration and data directories of one install.
type installDirs struct {
	config string
	data   string
}

// newInstallDirs returns fresh directories with a config.toml that binds an
// ephemeral port on the loopback interface.
func newInstallDirs(t *testing.T) installDirs {
	t.Helper()
	d := installDirs{config: t.TempDir(), data: t.TempDir()}
	writeConfig(t, d, "[server]\nport = 0\nbind = \"127.0.0.1\"\n")
	return d
}

func writeConfig(t *testing.T, d installDirs, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.config, "config.toml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// outpostEnv is the environment of one run: the install's directories and
// the given extra variables, with every OUTPOST_ variable of the test
// process removed.
func outpostEnv(d installDirs, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "OUTPOST_") || strings.HasPrefix(kv, "XDG_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "XDG_CONFIG_HOME="+d.config, "XDG_DATA_HOME="+d.data)
	return append(env, extra...)
}

// syncBuffer is a bytes.Buffer safe for a process writing while a test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// serving is a running `outpost serve`.
type serving struct {
	cmd    *exec.Cmd
	stdout *syncBuffer
	stderr *syncBuffer
	url    string
	exited chan struct{}
}

// startServe starts `outpost serve` with the arguments and environment and
// waits until it logs the address it listens on.
func startServe(t *testing.T, d installDirs, args []string, extraEnv ...string) *serving {
	t.Helper()
	s := &serving{stdout: &syncBuffer{}, stderr: &syncBuffer{}}
	s.cmd = exec.Command(outpostBin, append([]string{"serve"}, args...)...)
	s.cmd.Env = outpostEnv(d, extraEnv...)
	s.cmd.Stdout = s.stdout
	s.cmd.Stderr = s.stderr
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.exited = make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(s.exited) }()
	t.Cleanup(func() { s.stop(t) })
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if addr := listeningAddr(s.stderr.String()); addr != "" {
			s.url = "http://" + addr
			return s
		}
		select {
		case <-s.exited:
			t.Fatalf("outpost serve exited with code %d before listening\nstdout:\n%s\nstderr:\n%s", s.cmd.ProcessState.ExitCode(), s.stdout, s.stderr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("outpost serve did not report a listening address\nstdout:\n%s\nstderr:\n%s", s.stdout, s.stderr)
	return nil
}

// stop sends SIGTERM and waits for the process to exit.
func (s *serving) stop(t *testing.T) {
	t.Helper()
	select {
	case <-s.exited:
		return
	default:
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.exited:
	case <-time.After(20 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
}

// listeningAddr reads the address from apikit's "server listening" log line.
func listeningAddr(log string) string {
	sc := bufio.NewScanner(strings.NewReader(log))
	for sc.Scan() {
		var entry struct {
			Msg  string `json:"msg"`
			Addr string `json:"addr"`
		}
		if json.Unmarshal(sc.Bytes(), &entry) == nil && entry.Msg == "server listening" && entry.Addr != "" {
			return entry.Addr
		}
	}
	return ""
}

// runServe runs `outpost serve` expecting it to exit by itself, and returns
// its exit code, stdout and stderr.
func runServe(t *testing.T, d installDirs, args []string, extraEnv ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(outpostBin, append([]string{"serve"}, args...)...)
	cmd.Env = outpostEnv(d, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("outpost serve kept running; it was expected to exit\nstderr:\n%s", stderr.String())
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func getJSON(t *testing.T, url, token string, v any) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if v != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, v); err != nil {
			t.Fatalf("decoding %s: %v: %s", url, err, body)
		}
	}
	return resp.StatusCode
}

type orgEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func orgNames(t *testing.T, s *serving, token string) []string {
	t.Helper()
	var orgs []orgEntry
	if code := getJSON(t, s.url+"/api/v1/orgs", token, &orgs); code != http.StatusOK {
		t.Fatalf("GET /api/v1/orgs: status %d", code)
	}
	names := make([]string, 0, len(orgs))
	for _, o := range orgs {
		names = append(names, o.Name)
	}
	return names
}

func TestServe_FirstStartCreatesTeamAndPrintsTokenOnce(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{"flags", []string{"--admin-email", "admin@example.com", "--team-name", "acme"}, nil, "acme"},
		{"environment", nil, []string{"OUTPOST_ADMIN_EMAIL=admin@example.com", "OUTPOST_TEAM_NAME=crew"}, "crew"},
		{"default team name", []string{"--admin-email", "admin@example.com"}, nil, "team"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newInstallDirs(t)
			s := startServe(t, d, tc.args, tc.env...)
			tokens := adminTokenPattern.FindAllString(s.stdout.String(), -1)
			if len(tokens) != 1 {
				t.Fatalf("stdout holds %d admin tokens, want 1:\n%s", len(tokens), s.stdout)
			}
			if code := getJSON(t, s.url+"/healthz", "", nil); code != http.StatusOK {
				t.Fatalf("GET /healthz: status %d", code)
			}
			if got := orgNames(t, s, tokens[0]); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("organizations = %v, want [%s]", got, tc.want)
			}
			if _, err := os.Stat(filepath.Join(d.config, "admin_token")); !os.IsNotExist(err) {
				t.Fatalf("admin_token file still exists (stat error %v)", err)
			}
		})
	}
}

func TestServe_RestartKeepsTeamAndPrintsNoToken(t *testing.T) {
	d := newInstallDirs(t)
	first := startServe(t, d, []string{"--admin-email", "admin@example.com", "--team-name", "acme"})
	token := adminTokenPattern.FindString(first.stdout.String())
	if token == "" {
		t.Fatalf("first start printed no admin token:\n%s", first.stdout)
	}
	first.stop(t)

	later := []struct {
		name string
		args []string
		env  []string
	}{
		{"no flags and no environment", nil, nil},
		{"another team name", []string{"--team-name", "other"}, nil},
		{"another name and email from the environment", []string{"--admin-email", "someone@else.example"}, []string{"OUTPOST_TEAM_NAME=other"}},
	}
	for _, tc := range later {
		t.Run(tc.name, func(t *testing.T) {
			s := startServe(t, d, tc.args, tc.env...)
			if got := adminTokenPattern.FindAllString(s.stdout.String(), -1); len(got) != 0 {
				t.Fatalf("a later start printed an admin token:\n%s", s.stdout)
			}
			if got := orgNames(t, s, token); len(got) != 1 || got[0] != "acme" {
				t.Fatalf("organizations = %v, want [acme]", got)
			}
			s.stop(t)
		})
	}
}

func TestServe_FirstStartWithoutAdminEmailExits(t *testing.T) {
	d := newInstallDirs(t)
	code, stdout, stderr := runServe(t, d, []string{"--team-name", "early"})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1\nstderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "--admin-email") {
		t.Fatalf("stderr does not name --admin-email:\n%s", stderr)
	}
	if adminTokenPattern.MatchString(stdout) {
		t.Fatalf("stdout holds an admin token:\n%s", stdout)
	}
	if dbPath := filepath.Join(d.data, "apikit.db"); fileExists(dbPath) {
		db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		var n int
		err = db.QueryRow("SELECT COUNT(*) FROM orgs").Scan(&n)
		db.Close()
		if err == nil && n != 0 {
			t.Fatalf("the refused start left %d organizations", n)
		}
	}

	s := startServe(t, d, []string{"--admin-email", "admin@example.com", "--team-name", "acme"})
	tokens := adminTokenPattern.FindAllString(s.stdout.String(), -1)
	if len(tokens) != 1 {
		t.Fatalf("the following start printed %d admin tokens, want 1:\n%s", len(tokens), s.stdout)
	}
	if got := orgNames(t, s, tokens[0]); len(got) != 1 || got[0] != "acme" {
		t.Fatalf("organizations = %v, want [acme]", got)
	}
}

func TestServe_RefusedConfigExits(t *testing.T) {
	cases := []struct {
		name   string
		config string
	}{
		{"port out of range", "[server]\nport = 70000\n"},
		{"unparsable TOML", "[server\nport = = 1\n"},
		{"provider without client_id", "[server]\nport = 0\n\n[[oauth.providers]]\nname = \"github\"\nclient_secret = \"s\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newInstallDirs(t)
			writeConfig(t, d, tc.config)
			t.Setenv("XDG_CONFIG_HOME", d.config)
			t.Setenv("XDG_DATA_HOME", d.data)
			_, loadErr := apikit.LoadConfig()
			if loadErr == nil {
				t.Fatal("apikit.LoadConfig accepted the configuration")
			}
			code, stdout, stderr := runServe(t, d, []string{"--admin-email", "admin@example.com"})
			if code != 1 {
				t.Fatalf("exit code = %d, want 1\nstderr:\n%s", code, stderr)
			}
			if !strings.Contains(stderr, loadErr.Error()) {
				t.Fatalf("stderr does not hold %q:\n%s", loadErr.Error(), stderr)
			}
			if adminTokenPattern.MatchString(stdout) {
				t.Fatalf("stdout holds an admin token:\n%s", stdout)
			}
			entries, _ := os.ReadDir(d.data)
			if len(entries) != 0 {
				t.Fatalf("the data directory holds %d entries, want none", len(entries))
			}
		})
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
