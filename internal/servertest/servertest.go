// Package servertest runs a real Outpost server for tests: built through
// server.New, the constructor `outpost serve` uses, on a temporary
// database, listening on an ephemeral loopback port, with a fake `github`
// OAuth provider configured and, unless WithEngine gives another, the local
// test engine of enginetest as its container engine.
package servertest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/brief"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/intercept/intercepttest"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/rules"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/testutil"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// AdminEmail is the bootstrap admin email every test server starts with.
const AdminEmail = "admin@example.com"

// TeamName is the name of every test server's team.
const TeamName = "team"

// ExternalURL is the external_url every test server is configured with.
const ExternalURL = "http://outpost.test"

// RedirectURI is a redirect URI apikit accepts for every sign-in.
const RedirectURI = "http://localhost/callback"

var adminTokenPattern = regexp.MustCompile(`ak_admin_[0-9a-f]{64}`)

// Server is a running Outpost test server.
type Server struct {
	// URL is the server's base URL, http://127.0.0.1:<port>.
	URL string
	// AdminToken is the bootstrap admin token printed on the first start.
	AdminToken string
	// OAuth is the fake `github` provider the server is configured with.
	OAuth *testutil.FakeOAuth
	// Recorder holds every exchange when the server was built WithRecorder.
	Recorder *Recorder

	t                  testing.TB
	srv                *server.Server
	configDir, dataDir string

	mu       sync.Mutex
	adminKey string
	adminID  string

	stopOnce sync.Once
	stop     func()
}

type config struct {
	extraTOML       string
	recorder        bool
	logLevel        string
	configDir       string
	dataDir         string
	auditPruneEvery time.Duration
	engineSet       bool
	engine          engine.Engine
	options         []func(*server.Options)
	selfURL         bool
}

// Option configures New.
type Option func(*config)

// WithOIDCProvider adds an OpenID Connect provider with the given name and
// issuer to the configuration.
func WithOIDCProvider(name, issuer string) Option {
	return func(c *config) {
		c.extraTOML += fmt.Sprintf("\n[[oauth.providers]]\nname = %q\ntype = \"oidc\"\nissuer = %q\nclient_id = \"id\"\nclient_secret = \"secret\"\n", name, issuer)
	}
}

// WithLogLevel sets apikit's log level (default "error").
func WithLogLevel(level string) Option {
	return func(c *config) { c.logLevel = level }
}

// WithLogger gives the server the logger (server.Options.Logger).
func WithLogger(l *slog.Logger) Option {
	return WithOptions(func(o *server.Options) { o.Logger = l })
}

// OutpostScopes are the nine scopes Outpost registers for personal access
// tokens.
var OutpostScopes = []string{
	"tasks:read", "tasks:drive", "items:read", "items:write",
	"decisions:answer", "workspaces:admin", "team:admin", "team:read",
	"me:manage",
}

// ScopesBut returns every Outpost scope except the one named.
func ScopesBut(except string) []string {
	var out []string
	for _, s := range OutpostScopes {
		if s != except {
			out = append(out, s)
		}
	}
	return out
}

// WithDirs builds the server on the given configuration and data
// directories instead of new temporary ones; config.toml is written into
// the configuration directory. When the data directory's database is
// already bootstrapped, no admin token is printed and AdminToken stays
// empty.
func WithDirs(configDir, dataDir string) Option {
	return func(c *config) { c.configDir, c.dataDir = configDir, dataDir }
}

// WithAuditPruneEvery sets how often the running server removes audit
// entries older than a year.
func WithAuditPruneEvery(d time.Duration) Option {
	return func(c *config) { c.auditPruneEvery = d }
}

// WithEngine makes e the server's container engine; nil gives the server
// none, so that every call needing one fails as unreachable. Without it the
// server runs on a fresh enginetest.Local.
func WithEngine(e engine.Engine) Option {
	return func(c *config) { c.engine, c.engineSet = e, true }
}

// WithOpenHub makes fn open the workspaces' hubs in place of hub.Open, for
// the workspace handlers: a test records the Spec a registration opens and
// points the hub at a fake.
func WithOpenHub(fn func(hub.Spec) (hub.Hub, error)) Option {
	return WithOptions(func(o *server.Options) { o.OpenHub = fn })
}

// WithOptions changes the server's options after the test server set its
// own.
func WithOptions(fn func(*server.Options)) Option {
	return func(c *config) { c.options = append(c.options, fn) }
}

// WithUpstream makes u every host the egress proxy reaches: port 80 of a
// host goes to u's plain-HTTP listener, any other port to its TLS
// listener, and u's certificates are the ones the proxy trusts.
func WithUpstream(u *intercepttest.Upstream) Option {
	return WithOptions(func(o *server.Options) {
		o.UpstreamRoots = u.Roots()
		o.EgressDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			target := u.Addr()
			if _, port, _ := net.SplitHostPort(addr); port == "80" {
				target = u.PlainAddr()
			}
			var d net.Dialer
			return d.DialContext(ctx, network, target)
		}
	})
}

// WithCodexRefreshTimeout bounds how long a refresh of a Codex login
// waits for the token endpoint.
func WithCodexRefreshTimeout(d time.Duration) Option {
	return WithOptions(func(o *server.Options) { o.CodexTimeout = d })
}

// WithCABundlePaths makes paths where the server looks for a task image's
// CA bundle.
func WithCABundlePaths(paths ...string) Option {
	return WithOptions(func(o *server.Options) { o.CABundlePaths = paths })
}

// WithRecorder records every request and its answer in Server.Recorder.
func WithRecorder() Option {
	return func(c *config) { c.recorder = true }
}

// startMu serializes the starts of test servers: apikit finds the
// configuration and data directories in the XDG variables while server.New
// runs, and only then, so each start sets them and puts them back while it
// holds the lock.
var startMu sync.Mutex

// New starts a test server, shut down when the test ends. It sets the XDG
// directories only while the server starts and puts them back after, so
// parallel tests may each start servers of their own.
func New(t testing.TB, opts ...Option) *Server {
	t.Helper()
	cfg := config{logLevel: "error"}
	for _, o := range opts {
		o(&cfg)
	}
	s := &Server{t: t, OAuth: testutil.NewFakeOAuth(t)}

	configDir, dataDir := cfg.configDir, cfg.dataDir
	if configDir == "" || dataDir == "" {
		configDir, dataDir = t.TempDir(), t.TempDir()
	}
	bootstrapped := isBootstrapped(t, dataDir)
	port, externalURL := 0, ExternalURL
	if cfg.selfURL {
		port = freePort(t)
		externalURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	toml := fmt.Sprintf(`[server]
port = %d
bind = "127.0.0.1"
external_url = %q

[logging]
level = %q

[[oauth.providers]]
name = "github"
client_id = "outpost-test"
client_secret = "outpost-test-secret"
authorize_url = %q
token_url = %q
userinfo_url = %q
`, port, externalURL, cfg.logLevel, s.OAuth.AuthorizeURL(), s.OAuth.TokenURL(), s.OAuth.UserinfoURL()) + cfg.extraTOML
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	pre := []echo.MiddlewareFunc{refuseStreams}
	if cfg.recorder {
		s.Recorder = &Recorder{}
		pre = append(pre, s.Recorder.middleware())
	}
	eng := cfg.engine
	if !cfg.engineSet {
		local := enginetest.New()
		t.Cleanup(func() { _ = local.Close() })
		eng = local
	}
	var stdout bytes.Buffer
	serverOpts := server.Options{
		AdminEmail:      AdminEmail,
		TeamName:        TeamName,
		Stdout:          &stdout,
		Pre:             pre,
		AuditPruneEvery: cfg.auditPruneEvery,
		Engine:          eng,
		GuardBinary:     stubGuard(t),
		// Each server's egress proxy takes a free loopback port.
		EgressAddr: "127.0.0.1:0",
	}
	for _, fn := range cfg.options {
		fn(&serverOpts)
	}
	srv, err := startOn(configDir, dataDir, serverOpts)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	s.srv, s.configDir, s.dataDir = srv, configDir, dataDir
	s.AdminToken = adminTokenPattern.FindString(stdout.String())
	if s.AdminToken == "" && !bootstrapped {
		t.Fatalf("the first start printed no admin token: %q", stdout.String())
	}

	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	deadline := time.Now().Add(10 * time.Second)
	for srv.Addr() == "" {
		select {
		case err := <-done:
			t.Fatalf("server stopped before listening: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start listening")
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.URL = "http://" + srv.Addr()
	s.stop = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the server stopped with: %v", err)
		}
	}
	t.Cleanup(s.Shutdown)
	return s
}

// Restart shuts the server down and starts another on its directories with
// the options, which must name its engine again (WithEngine) to keep its
// containers; the new server knows the admin key the old one made.
func (s *Server) Restart(t testing.TB, opts ...Option) *Server {
	t.Helper()
	s.Shutdown()
	n := New(t, append([]Option{WithDirs(s.configDir, s.dataDir)}, opts...)...)
	s.mu.Lock()
	key, id := s.adminKey, s.adminID
	s.mu.Unlock()
	n.mu.Lock()
	n.adminKey, n.adminID, n.AdminToken = key, id, s.AdminToken
	n.mu.Unlock()
	return n
}

// Shutdown shuts the server down and waits until it has stopped and closed
// its database, as the end of the test does; a test that builds another
// server on the same directories (WithDirs) calls it first. Only the first
// call does anything.
func (s *Server) Shutdown() { s.stopOnce.Do(s.stop) }

// startOn builds a server with server.New while the XDG variables name the
// configuration and data directories, and puts the variables back after.
func startOn(configDir, dataDir string, opts server.Options) (*server.Server, error) {
	startMu.Lock()
	defer startMu.Unlock()
	for name, dir := range map[string]string{"XDG_CONFIG_HOME": configDir, "XDG_DATA_HOME": dataDir} {
		old, set := os.LookupEnv(name)
		if err := os.Setenv(name, dir); err != nil {
			return nil, err
		}
		defer func() {
			if set {
				_ = os.Setenv(name, old)
			} else {
				_ = os.Unsetenv(name)
			}
		}()
	}
	return server.New(context.Background(), opts)
}

// isBootstrapped reports whether the data directory holds a database whose
// bootstrap has run, so that a start on it prints no admin token.
func isBootstrapped(t testing.TB, dataDir string) bool {
	t.Helper()
	path := filepath.Join(dataDir, "apikit.db")
	if _, err := os.Stat(path); err != nil {
		return false
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var done bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM admin_config WHERE key = 'admin_token_hash')`).Scan(&done); err != nil {
		return false
	}
	return done
}

// ConfigDir is the server's configuration directory, which holds
// config.toml and the secret key.
func (s *Server) ConfigDir() string { return s.configDir }

// TeamID is the id of the team's organization.
func (s *Server) TeamID() string { return s.srv.TeamID() }

// Server is the *server.Server the test server runs.
func (s *Server) Server() *server.Server { return s.srv }

// Engine is the server's container engine.
func (s *Server) Engine() engine.Engine { return s.srv.Engine() }

// LocalEngine is the server's engine when it is an enginetest.Local, the
// default, and nil otherwise.
func (s *Server) LocalEngine() *enginetest.Local {
	local, _ := s.srv.Engine().(*enginetest.Local)
	return local
}

// Tasks is the server's runner of task sessions.
func (s *Server) Tasks() *tasks.Runner { return s.srv.Tasks() }

// Rules writes the rules and keeps issues told: tests run its
// RunIssueUpdates.
func (s *Server) Rules() *rules.Handlers { return s.srv.Rules() }

// Brief sends the members' daily briefs: tests run its RunOnce.
func (s *Server) Brief() *brief.Handlers { return s.srv.Brief() }

// Items serves the server's work items and runs their sessions.
func (s *Server) Items() *items.Handlers { return s.srv.Items() }

// Notify is the server's notification worker.
func (s *Server) Notify() *notify.Worker { return s.srv.Notify() }

// AuditPruneEvery is how often the server removes old audit entries.
func (s *Server) AuditPruneEvery() time.Duration { return s.srv.AuditPruneEvery() }

// SweepEvery is how often the server deletes the volumes of tasks archived
// long ago.
func (s *Server) SweepEvery() time.Duration { return s.srv.SweepEvery() }

// DB is the database the server opened.
func (s *Server) DB() *apikit.DB { return s.srv.DB() }

// Vault is the server's vault, under the secret key in its configuration
// directory.
func (s *Server) Vault() *vault.Vault { return s.srv.Vault() }

// ProxyCA is the egress proxy's CA certificate, in PEM.
func (s *Server) ProxyCA() []byte { return s.srv.ProxyCA() }

// Response is one answer of the server.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON decodes the body into v, failing the test when it is not JSON.
func (r *Response) JSON(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decoding the answer (status %d): %v: %s", r.Status, err, r.Body)
	}
}

// ErrorMessage is the message of apikit's error envelope, or "".
func (r *Response) ErrorMessage() string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &env)
	return env.Error.Message
}

// Do sends a request with the credential (none when empty) and a JSON body
// (none when nil), and returns the answer.
func (s *Server) Do(t testing.TB, method, path, credential string, body any) *Response {
	t.Helper()
	if body == nil {
		return s.DoRaw(t, method, path, credential, nil)
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return s.DoRaw(t, method, path, credential, b)
}

// DoRaw sends a request with the credential (none when empty) and the body
// bytes as they are, typed as JSON (no body when nil), and returns the
// answer. It sends bodies that are not JSON, or not a JSON object.
func (s *Server) DoRaw(t testing.TB, method, path, credential string, body []byte) *Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	return s.send(t, method, path, credential, reader)
}

// DoChunked sends the body bytes like DoRaw, but without a Content-Length:
// the request's length is unknown until its end, so it goes chunked.
func (s *Server) DoChunked(t testing.TB, method, path, credential string, body []byte) *Response {
	t.Helper()
	// A reader of unknown length hides the body's size from the client.
	return s.send(t, method, path, credential, io.MultiReader(bytes.NewReader(body)))
}

// send sends a request with the credential (none when empty) and the body
// (none when nil), typed as JSON, and returns the answer.
func (s *Server) send(t testing.TB, method, path, credential string, body io.Reader) *Response {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: b}
}

// SignInAnswer is the body of a successful sign-in.
type SignInAnswer struct {
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Email    string `json:"email"`
		Role     string `json:"role"`
	} `json:"user"`
	APIKey struct {
		Key       string  `json:"key"`
		KeyID     string  `json:"key_id"`
		ExpiresAt *string `json:"expires_at"`
	} `json:"api_key"`
}

// SignInRequest completes a sign-in through the fake `github` provider for
// the person with this login and email, and returns the raw answer.
func (s *Server) SignInRequest(t testing.TB, login, email string) *Response {
	t.Helper()
	return s.Do(t, http.MethodPost, "/api/v1/auth/callback", "", map[string]any{
		"provider":     "github",
		"code":         s.OAuth.Code(login, email),
		"redirect_uri": RedirectURI,
	})
}

// SignIn signs a person in and returns their user id and new API key.
func (s *Server) SignIn(t testing.TB, login, email string) (userID, apiKey string) {
	t.Helper()
	r := s.SignInRequest(t, login, email)
	if r.Status != http.StatusOK {
		t.Fatalf("signing %s in: status %d: %s", login, r.Status, r.Body)
	}
	var a SignInAnswer
	r.JSON(t, &a)
	return a.User.ID, a.APIKey.Key
}

// CreatePAT creates a personal access token with the scopes for the holder
// of the API key and returns it.
func (s *Server) CreatePAT(t testing.TB, apiKey string, scopes ...string) string {
	t.Helper()
	if scopes == nil {
		scopes = []string{}
	}
	r := s.Do(t, http.MethodPost, "/api/v1/user/tokens", apiKey, map[string]any{
		"name":        fmt.Sprintf("pat-%d", time.Now().UnixNano()),
		"permissions": scopes,
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a PAT: status %d: %s", r.Status, r.Body)
	}
	var a struct {
		Token string `json:"token"`
	}
	r.JSON(t, &a)
	if a.Token == "" {
		t.Fatalf("creating a PAT: no token in %s", r.Body)
	}
	return a.Token
}

// AdminKey signs the bootstrap admin in once and returns their user id and
// API key; they are the team's first Admin. Later calls return the same key
// (signing in again would revoke it).
func (s *Server) AdminKey(t testing.TB) (userID, apiKey string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adminKey == "" {
		s.adminID, s.adminKey = s.SignIn(t, "admin", AdminEmail)
	}
	return s.adminID, s.adminKey
}

// Invite is a created invite.
type Invite struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expires_at"`
	Token     string `json:"token"`
	URL       string `json:"url"`
}

// CreateInvite creates an invite with the role through the credential.
func (s *Server) CreateInvite(t testing.TB, credential, role string) Invite {
	t.Helper()
	r := s.Do(t, http.MethodPost, "/api/v1/team/invites", credential, map[string]any{"role": role})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a %s invite: status %d: %s", role, r.Status, r.Body)
	}
	var inv Invite
	r.JSON(t, &inv)
	return inv
}

// Accept accepts the invite token with the API key and returns the answer.
func (s *Server) Accept(t testing.TB, apiKey, token string) *Response {
	t.Helper()
	return s.Do(t, http.MethodPost, "/api/v1/invites/"+token+"/accept", apiKey, nil)
}

// MakeMember signs a person in with login and <login>@example.com and has
// them accept a member invite the admin token created.
func (s *Server) MakeMember(t testing.TB, login string) (userID, apiKey string) {
	t.Helper()
	return s.join(t, login, "member")
}

// MakeAdmin signs a person in and has them accept an admin invite the admin
// token created.
func (s *Server) MakeAdmin(t testing.TB, login string) (userID, apiKey string) {
	t.Helper()
	return s.join(t, login, "admin")
}

func (s *Server) join(t testing.TB, login, role string) (string, string) {
	t.Helper()
	id, key := s.SignIn(t, login, login+"@example.com")
	inv := s.CreateInvite(t, s.AdminToken, role)
	if r := s.Accept(t, key, inv.Token); r.Status != http.StatusOK {
		t.Fatalf("%s accepting a %s invite: status %d: %s", login, role, r.Status, r.Body)
	}
	return id, key
}

// ClosedPortURL returns an http URL on the loopback interface where nothing
// listens.
func ClosedPortURL(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

// Exchange is one request and its answer, as the recorder saw them.
type Exchange struct {
	Method string
	Path   string
	// Query is the request's raw query string, without the "?"; "" for
	// none.
	Query       string
	RequestBody []byte
	// Authorization is the request's Authorization header.
	Authorization string
	Status        int
	ResponseBody  []byte
}

// Recorder records the exchanges of a server built WithRecorder.
type Recorder struct {
	mu        sync.Mutex
	exchanges []Exchange
}

// Exchanges returns the exchanges recorded so far.
func (r *Recorder) Exchanges() []Exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Exchange(nil), r.exchanges...)
}

// recordedPath and recordedQuery are the context keys of the path and the
// raw query a request arrived with: the server may rewrite the request's
// URL before the answer is recorded.
const (
	recordedPath  = "servertest.path"
	recordedQuery = "servertest.query"
)

func (r *Recorder) middleware() echo.MiddlewareFunc {
	dump := middleware.BodyDump(func(c echo.Context, reqBody, resBody []byte) {
		path, _ := c.Get(recordedPath).(string)
		query, _ := c.Get(recordedQuery).(string)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.exchanges = append(r.exchanges, Exchange{
			Method:        c.Request().Method,
			Path:          path,
			Query:         query,
			RequestBody:   reqBody,
			Authorization: c.Request().Header.Get("Authorization"),
			Status:        c.Response().Status,
			ResponseBody:  resBody,
		})
	})
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		h := dump(next)
		return func(c echo.Context) error {
			path, query, _ := strings.Cut(c.Request().URL.RequestURI(), "?")
			c.Set(recordedPath, path)
			c.Set(recordedQuery, query)
			return h(c)
		}
	}
}

// stubGuardScript stands in for the guard in a test server that does not
// run the real one: it allows every tool call and every push.
const stubGuardScript = `#!/bin/sh
# The test servers' stand-in for outpost guard: it allows everything.
[ "$2" = pre-push ] && exit 0
cat > /dev/null
echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","permissionDecisionReason":"allowed by the test guard"}}'
`

// stubGuard writes the stand-in guard for the test and answers its path:
// copying a server's own test binary into every session would be slow,
// and it is no guard.
func stubGuard(t testing.TB) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outpost")
	if err := os.WriteFile(path, []byte(stubGuardScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

var outpostBinary struct {
	once sync.Once
	path string
	err  error
}

// OutpostBinary builds cmd/outpost with the tag e2e_local once per test
// binary and answers its path, for a server whose sessions run the real
// guard.
func OutpostBinary(t testing.TB) string {
	t.Helper()
	outpostBinary.once.Do(func() {
		dir, err := os.MkdirTemp("", "outpost-binary-")
		if err != nil {
			outpostBinary.err = err
			return
		}
		path := filepath.Join(dir, "outpost")
		cmd := exec.Command("go", "build", "-tags", "e2e_local", "-o", path, "./cmd/outpost")
		cmd.Dir = moduleRoot()
		if out, err := cmd.CombinedOutput(); err != nil {
			outpostBinary.err = fmt.Errorf("building cmd/outpost: %v\n%s", err, out)
			return
		}
		outpostBinary.path = path
	})
	if outpostBinary.err != nil {
		t.Fatal(outpostBinary.err)
	}
	return outpostBinary.path
}

// moduleRoot is the directory of the module this file is in.
func moduleRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// WithOAuthProvider configures a further sign-in provider named name served
// by fake. apikit takes a provider of the github type under the name github
// alone, so this one is of the oidc type with the fake's endpoints written
// out, which the fake answers too.
func WithOAuthProvider(name string, fake *testutil.FakeOAuth) Option {
	return func(c *config) {
		c.extraTOML += fmt.Sprintf("\n[[oauth.providers]]\nname = %q\ntype = \"oidc\"\nclient_id = \"outpost-test\"\nclient_secret = \"outpost-test-secret\"\nauthorize_url = %q\ntoken_url = %q\nuserinfo_url = %q\n",
			name, fake.AuthorizeURL(), fake.TokenURL(), fake.UserinfoURL())
	}
}

// WithSelfExternalURL makes the server listen on a port reserved for it and
// gives http://127.0.0.1:<port>, its own address, as its external_url, so
// that a browser on the server's address signs in and is sent back there.
func WithSelfExternalURL() Option {
	return func(c *config) { c.selfURL = true }
}

// freePort reserves a free loopback port and returns it, closed again.
func freePort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// DropStreams ends every open event stream of every server in the process,
// as package events' CloseStreams does; a client reconnects with its last
// event's id.
func DropStreams() { events.CloseStreams() }

// refusedStreams is how many more requests of the event stream are
// answered 503.
var refusedStreams atomic.Int64

// RefuseStreams makes the servers of the process answer the next n
// requests of the event stream 503 "refused by the test"; 0 ends a
// refusal.
func RefuseStreams(n int) { refusedStreams.Store(int64(n)) }

// refuseStreams answers a request of the event stream 503 while
// RefuseStreams has refusals left.
func refuseStreams(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if c.Request().URL.Path == server.MountPoint+"/events" {
			for {
				left := refusedStreams.Load()
				if left <= 0 {
					break
				}
				if refusedStreams.CompareAndSwap(left, left-1) {
					return c.JSON(http.StatusServiceUnavailable, map[string]any{
						"error": map[string]any{"code": http.StatusServiceUnavailable, "message": "refused by the test"},
					})
				}
			}
		}
		return next(c)
	}
}
