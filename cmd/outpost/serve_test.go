package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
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
	// The e2e_local tag lets a test choose the local test engine with
	// OUTPOST_ENGINE=local; a run without that variable uses the Podman
	// engine every build ships.
	build := exec.Command("go", "build", "-tags", "e2e_local", "-o", outpostBin, ".")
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
	// Each server's egress proxy takes a free loopback port.
	env = append(env, "XDG_CONFIG_HOME="+d.config, "XDG_DATA_HOME="+d.data, "OUTPOST_EGRESS_ADDR=127.0.0.1:0")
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
	var keys [][]byte
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newInstallDirs(t)
			s := startServe(t, d, tc.args, tc.env...)
			key := secretKey(t, d)
			for _, k := range keys {
				if bytes.Equal(k, key) {
					t.Fatalf("a first start in another configuration directory wrote the same secret key %x", key)
				}
			}
			keys = append(keys, key)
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
	key := secretKey(t, d)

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
			if got := secretKey(t, d); !bytes.Equal(got, key) {
				t.Fatalf("the restart changed the secret key from %x to %x", key, got)
			}
		})
	}
}

// secretKey returns the install's secret key file, failing the test unless
// it is 32 bytes, not all zero, with permission bits 0600.
func secretKey(t *testing.T, d installDirs) []byte {
	t.Helper()
	path := filepath.Join(d.config, "secret.key")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("secret key file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("secret key file mode = %#o, want 0600", mode)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 {
		t.Fatalf("secret key file is %d bytes, want 32", len(key))
	}
	if bytes.Equal(key, make([]byte, 32)) {
		t.Fatal("secret key file is 32 zero bytes")
	}
	return key
}

// freePort returns a loopback TCP port nothing listened on a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// seedSealedRow inserts one row holding a sealed value into table, through
// the install's database file.
func seedSealedRow(t *testing.T, d installDirs, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(d.data, "apikit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sealed := bytes.Repeat([]byte{0xa5}, 40)
	at := "2026-01-02T03:04:05.000Z"
	switch table {
	case "outpost_secrets":
		_, err = db.Exec(`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at, updated_by)
			VALUES ('7f9c2ba4-e88f-4e6c-9b51-1a2b3c4d5e6f', 'team', '', 'NPM_TOKEN', ?, ?, NULL)`, sealed, at)
	case "outpost_agent_accounts":
		_, err = db.Exec(`INSERT INTO outpost_agent_accounts (id, owner_id, agent, kind, name, sealed, created_at, created_by)
			VALUES ('0d6a3f1e-5b7c-4d2e-8f90-a1b2c3d4e5f6', '', 'codex', 'api_key', 'ci', ?, ?, NULL)`, sealed, at)
	case "outpost_workspaces":
		_, err = db.Exec(`INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch,
			  health_command, health_timeout_s, image, credential, items_allowed, items_reason, weak_policy,
			  state, state_reason, models, paused, created_at, created_by)
			VALUES ('3c1e2d4f-6a7b-4c8d-9e0f-a1b2c3d4e5f7', 'web', 'parley', 'web', 'http://parley.test', '', 'main',
			  'true', 600, 'img', ?, 1, '', 0, 'green', '', '{}', 0, ?, NULL)`, sealed, at)
	default:
		t.Fatalf("no seed for table %q", table)
	}
	if err != nil {
		t.Fatalf("seeding %s: %v", table, err)
	}
}

// seedAuditEntry inserts an audit entry written at the time into the
// install's database file and returns its id.
func seedAuditEntry(t *testing.T, d installDirs, at time.Time) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(d.data, "apikit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(`INSERT INTO outpost_audit (at, actor_kind, actor_id, action, subject_kind, subject_id, details)
		VALUES (?, 'admin_token', '', 'secret.set', 'team_secret', 'NPM_TOKEN', '{}')`,
		at.UTC().Format(audit.TimeLayout))
	if err != nil {
		t.Fatalf("seeding an audit entry: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// auditEntryExists reports whether the install's audit log holds the entry.
func auditEntryExists(t *testing.T, d installDirs, id int64) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(d.data, "apikit.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var found bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM outpost_audit WHERE id = ?)`, id).Scan(&found); err != nil {
		t.Fatalf("reading the audit log: %v", err)
	}
	return found
}

// dialer tries to connect to addr every 20 ms until stopped, and reports
// whether any attempt connected.
type dialer struct {
	stop      chan struct{}
	done      chan struct{}
	connected bool
}

func startDialer(addr string) *dialer {
	d := &dialer{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(d.done)
		for {
			if conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
				conn.Close()
				d.connected = true
			}
			select {
			case <-d.stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	return d
}

// connectedAny stops the dialer and reports whether it ever connected.
func (d *dialer) connectedAny() bool {
	close(d.stop)
	<-d.done
	return d.connected
}

func TestServe_SecretKeyMissingOrBroken(t *testing.T) {
	type keyState struct {
		name   string
		change func(key []byte) []byte // nil deletes the file
	}
	deleted := keyState{"secret.key deleted", nil}
	short := keyState{"secret.key truncated to 31 bytes", func(k []byte) []byte { return k[:31] }}
	long := keyState{"secret.key extended to 33 bytes", func(k []byte) []byte { return append(k, 0x5a) }}

	type tc struct {
		seed  string // the table holding a sealed row, or "" for none
		state keyState
	}
	var cases []tc
	for _, seed := range []string{"outpost_secrets", "outpost_agent_accounts"} {
		for _, st := range []keyState{deleted, short, long} {
			cases = append(cases, tc{seed, st})
		}
	}
	// A workspace's hub credential is sealed with the same key.
	cases = append(cases, tc{"outpost_workspaces", deleted})
	cases = append(cases, tc{"", short}, tc{"", long})

	for _, c := range cases {
		seedName := "no sealed row"
		if c.seed != "" {
			seedName = "sealed row in " + c.seed
		}
		t.Run(seedName+", "+c.state.name, func(t *testing.T) {
			d := installDirs{config: t.TempDir(), data: t.TempDir()}
			port := freePort(t)
			writeConfig(t, d, fmt.Sprintf("[server]\nport = %d\nbind = \"127.0.0.1\"\n", port))
			first := startServe(t, d, []string{"--admin-email", "admin@example.com"})
			first.stop(t)

			path := filepath.Join(d.config, "secret.key")
			key := secretKey(t, d)
			if c.seed != "" {
				seedSealedRow(t, d, c.seed)
			}
			// An entry past the year the log keeps, which only a start that
			// goes on to serve may prune.
			oldEntry := seedAuditEntry(t, d, time.Now().Add(-400*24*time.Hour))
			var want string
			var changed []byte
			if c.state.change == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				want = "secret key missing: " + path
			} else {
				changed = c.state.change(bytes.Clone(key))
				if err := os.WriteFile(path, changed, 0o600); err != nil {
					t.Fatal(err)
				}
				want = "secret key " + path + " is not 32 bytes"
			}

			dial := startDialer(fmt.Sprintf("127.0.0.1:%d", port))
			code, stdout, stderr := runServe(t, d, nil)
			if dial.connectedAny() {
				t.Errorf("a connection to port %d succeeded while the refused start ran", port)
			}
			if code != 1 {
				t.Fatalf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, want) {
				t.Fatalf("stderr does not hold %q:\n%s", want, stderr)
			}
			got, err := os.ReadFile(path)
			switch {
			case changed == nil && !os.IsNotExist(err):
				t.Fatalf("the refused start wrote a secret key file (read error %v)", err)
			case changed != nil && err != nil:
				t.Fatalf("reading the key file after the refused start: %v", err)
			case changed != nil && !bytes.Equal(got, changed):
				t.Fatalf("the refused start rewrote the key file: %x, want %x", got, changed)
			}
			if !auditEntryExists(t, d, oldEntry) {
				t.Fatal("the refused start pruned the audit log")
			}
		})
	}
}

func TestServeOptions_ProxyGitLabHosts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		env  string
		want []string
	}{
		{"the flag, twice", []string{"--proxy-gitlab-host", "git.a.test", "--proxy-gitlab-host", "gl.b.test"}, "", []string{"git.a.test", "gl.b.test"}},
		{"the variable", nil, " git.a.test , gl.b.test ", []string{"git.a.test", "gl.b.test"}},
		{"the flag over the variable", []string{"--proxy-gitlab-host", "git.a.test"}, "gl.b.test", []string{"git.a.test"}},
		{"neither", nil, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := newServeCmd()
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}
			opts, err := serveOptions(cmd, func(k string) string {
				if k == "OUTPOST_PROXY_GITLAB_HOSTS" {
					return tc.env
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(opts.ProxyGitLabHosts, tc.want) {
				t.Fatalf("ProxyGitLabHosts %q, want %q", opts.ProxyGitLabHosts, tc.want)
			}
		})
	}
}

func TestServe_StoredProxyCANeedsTheSecretKey(t *testing.T) {
	d := newInstallDirs(t)
	first := startServe(t, d, []string{"--admin-email", "admin@example.com"})
	first.stop(t)
	// The first start stored the egress proxy's CA, sealed: no other
	// sealed value exists.
	path := filepath.Join(d.config, "secret.key")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runServe(t, d, nil)
	if code != 1 || !strings.Contains(stderr, "secret key missing: ") {
		t.Fatalf("exit code %d, want 1 and \"secret key missing: \"\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if fileExists(path) {
		t.Fatal("the refused start wrote a new secret key")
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

// fakeLibpod is a libpod API that answers _ping and records the path of
// every request. It listens on a unix socket in a short temporary
// directory; where the host forbids binding a unix socket, as a sandbox
// may, it listens on a loopback TCP port instead, which the engine reaches
// the same way through a tcp:// URL.
type fakeLibpod struct {
	// url is the socket's URL, unix://<path> or tcp://127.0.0.1:<port>.
	url string

	mu    sync.Mutex
	paths []string
}

func startFakeLibpod(t *testing.T) *fakeLibpod {
	t.Helper()
	f := &fakeLibpod{}
	path := filepath.Join(shortTempDir(t), "podman.sock")
	ln, err := net.Listen("unix", path)
	switch {
	case err == nil:
		f.url = "unix://" + path
	case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES):
		t.Logf("binding a unix socket is not permitted here (%v); the fake libpod listens on loopback TCP", err)
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		f.url = "tcp://" + ln.Addr().String()
	default:
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/libpod/_ping") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "OK")
			return
		}
		http.NotFound(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

// pinged reports whether the fake answered a _ping.
func (f *fakeLibpod) pinged() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if strings.HasSuffix(p, "/libpod/_ping") {
			return true
		}
	}
	return false
}

// shortTempDir is a temporary directory whose path leaves room for a unix
// socket's name within the 104 bytes macOS allows.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "op-")
	if err == nil && len(dir) > 60 {
		os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "op-")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// waitFor polls cond every 20 ms until it holds or within has passed, and
// reports whether it held.
func waitFor(within time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(within)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestServe_PingsTheEngine(t *testing.T) {
	// outpostEnv drops every OUTPOST_ variable of the test process, so
	// OUTPOST_ENGINE is unset and the binary uses the Podman engine it
	// ships with, not the local test engine.
	adminArgs := []string{"--admin-email", "admin@example.com"}
	cases := []struct {
		name string
		run  func(t *testing.T, d installDirs, socket string) *serving
	}{
		{"socket from --engine-socket", func(t *testing.T, d installDirs, socket string) *serving {
			return startServe(t, d, append(adminArgs, "--engine-socket", socket), "OUTPOST_ENGINE_SOCKET=unix:///nonexistent/other.sock")
		}},
		{"socket from OUTPOST_ENGINE_SOCKET without the flag", func(t *testing.T, d installDirs, socket string) *serving {
			return startServe(t, d, adminArgs, "OUTPOST_ENGINE_SOCKET="+socket, "CONTAINER_HOST=unix:///nonexistent/other.sock")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := startFakeLibpod(t)
			s := tc.run(t, newInstallDirs(t), fake.url)
			if !waitFor(2*time.Second, fake.pinged) {
				t.Fatalf("the engine at %s recorded no _ping within 2 s\nstderr:\n%s", fake.url, s.stderr)
			}
			if code := getJSON(t, s.url+"/healthz", "", nil); code != http.StatusOK {
				t.Fatalf("GET /healthz: status %d", code)
			}
			if strings.Contains(s.stderr.String(), "container engine unreachable") {
				t.Fatalf("the log warns of an unreachable engine that answered its ping:\n%s", s.stderr)
			}
		})
	}

	t.Run("an engine that does not answer leaves the server serving", func(t *testing.T) {
		socket := "unix://" + filepath.Join(shortTempDir(t), "nobody.sock")
		s := startServe(t, newInstallDirs(t), append(adminArgs, "--engine-socket", socket))
		if code := getJSON(t, s.url+"/healthz", "", nil); code != http.StatusOK {
			t.Fatalf("GET /healthz: status %d", code)
		}
		if !waitFor(10*time.Second, func() bool { return strings.Contains(s.stderr.String(), "container engine unreachable") }) {
			t.Fatalf("the log holds no \"container engine unreachable\":\n%s", s.stderr)
		}
		if code := getJSON(t, s.url+"/healthz", "", nil); code != http.StatusOK {
			t.Fatalf("GET /healthz after the warning: status %d", code)
		}
	})
}

func TestServe_TaskLimitsFromFlagsOrEnvironment(t *testing.T) {
	env := map[string]string{"OUTPOST_TASK_CPUS": "1.5", "OUTPOST_TASK_MEMORY_MB": "2048", "OUTPOST_MAX_AWAKE": "3"}
	getenv := func(k string) string { return env[k] }
	cases := []struct {
		name string
		args []string
		env  func(string) string
		want limits
	}{
		{"unset", nil, func(string) string { return "" }, limits{}},
		{"environment", nil, getenv, limits{cpus: 1.5, memoryMB: 2048, maxAwake: 3}},
		{"flags win", []string{"--task-cpus", "4", "--task-memory-mb", "8192", "--max-awake", "10"}, getenv,
			limits{cpus: 4, memoryMB: 8192, maxAwake: 10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newServeCmd()
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}
			cpus, _ := cmd.Flags().GetFloat64("task-cpus")
			mem, _ := cmd.Flags().GetInt("task-memory-mb")
			awake, _ := cmd.Flags().GetInt("max-awake")
			got, err := taskLimits(cmd, cpus, mem, awake, tc.env)
			if err != nil || got != tc.want {
				t.Fatalf("taskLimits = %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
	bad := func(string) string { return "many" }
	if _, err := taskLimits(newServeCmd(), 0, 0, 0, bad); err == nil {
		t.Fatal("a value that is not a number was taken")
	}
	spawns := func(k string) string { return map[string]string{"OUTPOST_SPAWNS_PER_DAY": "-1"}[k] }
	if _, err := taskLimits(newServeCmd(), 0, 0, 0, spawns); err == nil || !strings.Contains(err.Error(), "spawns-per-day") {
		t.Fatalf("a negative spawn limit gave %v, want it refused", err)
	}
}

// mcpRecorder is a listener that records the MCP requests sessions send,
// each answered with an empty JSON-RPC result.
type mcpRecorder struct {
	mu    sync.Mutex
	calls []string // "<method> <path> <Authorization>"
}

func (m *mcpRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.calls = append(m.calls, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
}

func (m *mcpRecorder) list() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

func TestServe_SessionURL(t *testing.T) {
	for _, viaFlag := range []bool{true, false} {
		rec := &mcpRecorder{}
		l := httptest.NewServer(rec)
		t.Cleanup(l.Close)
		var args, env []string
		if viaFlag {
			args = []string{"--session-url", l.URL}
		} else {
			env = []string{"OUTPOST_SESSION_URL=" + l.URL}
		}
		j, _ := taskServingWith(t, args, env...)
		cliJSON(t, j, j.memberKey, "", nil, "tasks", "create", "--workspace", "web",
			"--agent", "claude-code", "--model", "sonnet", "--prompt", `mcp get_task {"number":1}`)
		waitTask(t, j, j.memberKey, 1, "idle")
		calls := rec.list()
		if len(calls) != 1 || !strings.HasPrefix(calls[0], "POST /api/v1/mcp Bearer ak_pat_") {
			t.Fatalf("session URL from the flag %v: the listener received %q, want one POST /api/v1/mcp with a Bearer token", viaFlag, calls)
		}
	}
}

func TestServe_NotifyCommand(t *testing.T) {
	for _, viaFlag := range []bool{true, false} {
		out := filepath.Join(t.TempDir(), "out")
		var args, env []string
		if viaFlag {
			args = []string{"--notify-command", "cat >> " + out}
		} else {
			env = []string{"OUTPOST_NOTIFY_COMMAND=cat >> " + out}
		}
		j, _ := taskServingWith(t, args, env...)
		_, adminKey := signIn(t, j, "admin", e2eAdminEmail)
		cliJSON(t, j, adminKey, "", nil, "workspaces", "set", "web", "--health", "true")
		cliJSON(t, j, adminKey, "", nil, "workspaces", "recheck", "web")
		cliJSON(t, j, adminKey, "", nil, "workspaces", "set", "web", "--health", "false")
		cliJSON(t, j, adminKey, "", nil, "workspaces", "recheck", "web")
		deadline := time.Now().Add(20 * time.Second)
		for {
			raw, _ := os.ReadFile(out)
			var e map[string]any
			if json.Unmarshal(raw, &e) == nil && e["type"] == "workspace_red" && e["title"] == "Workspace web is red" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("via the flag %v: the notify command wrote %q", viaFlag, raw)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}
