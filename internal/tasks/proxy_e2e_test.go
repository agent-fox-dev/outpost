package tasks_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/intercept/intercepttest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// egressed is a fixture whose egress proxy reaches only u, with the
// workspace web.
type egressed struct {
	*fixture
	u *intercepttest.Upstream
}

func newEgressed(t *testing.T, files map[string]string, opts ...servertest.Option) *egressed {
	t.Helper()
	u := intercepttest.NewUpstream(t)
	f := newFixture(t, append([]servertest.Option{servertest.WithUpstream(u), servertest.WithOptions(func(o *server.Options) {
		o.EgressAddr = "127.0.0.1:0"
		o.ReviewTimeout = 5 * time.Second
	})}, opts...)...)
	// The sessions, run on the host, reach the server at its own address.
	f.s.Tasks().SetSessionURL(func() string { return f.s.URL })
	f.gitWorkspace(t, "web", files)
	return &egressed{fixture: f, u: u}
}

// task creates a task of the member's in the mode with the prompt and
// waits for its first turn to end.
func (p *egressed) task(t *testing.T, mode, prompt string) int64 {
	t.Helper()
	v := p.create(t, p.memberKey, taskBody("web", prompt, map[string]any{"mode": mode}))
	p.waitState(t, v.Number, "idle")
	return v.Number
}

// auth is task n's proxy credentials, user:password.
func (p *egressed) auth(t *testing.T, n int64) string {
	t.Helper()
	secret := p.stored(t, n, "proxy_secret")
	if secret == "" {
		t.Fatalf("task %d has no proxy secret", n)
	}
	return fmt.Sprintf("t%d:%s", n, secret)
}

// caPool trusts the server's proxy CA alone.
func (p *egressed) caPool(t *testing.T) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(p.s.ProxyCA()) {
		t.Fatal("ProxyCA holds no certificate")
	}
	return pool
}

// tunnel is the client's end of a CONNECT through the egress proxy.
type tunnel struct {
	status int
	body   string
	conn   net.Conn
	br     *bufio.Reader
}

// connect sends CONNECT hostport to the egress proxy with the proxy
// credentials auth (none when empty).
func (p *egressed) connect(t *testing.T, auth, hostport string) *tunnel {
	t.Helper()
	conn, err := net.DialTimeout("tcp", p.s.Server().EgressAddr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	head := "CONNECT " + hostport + " HTTP/1.1\r\nHost: " + hostport + "\r\n"
	if auth != "" {
		head += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(auth)) + "\r\n"
	}
	if _, err := io.WriteString(conn, head+"\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("reading the answer to CONNECT %s: %v", hostport, err)
	}
	tn := &tunnel{status: resp.StatusCode, conn: conn, br: br}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		tn.body = strings.TrimSpace(string(b))
	}
	return tn
}

// tls completes TLS on the tunnel for the host, trusting the roots alone.
func (tn *tunnel) tls(t *testing.T, host string, roots *x509.CertPool) *tls.Conn {
	t.Helper()
	if tn.status != http.StatusOK {
		t.Fatalf("the CONNECT to %s answered %d %q", host, tn.status, tn.body)
	}
	tc := tls.Client(tn.conn, &tls.Config{ServerName: host, RootCAs: roots})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("TLS to %s: %v", host, err)
	}
	return tc
}

// send writes the request on the connection and answers the status and
// body of its answer.
func send(t *testing.T, conn net.Conn, req *http.Request) (int, string) {
	t.Helper()
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatalf("reading the answer to %s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

// get is a GET of https://<host><path> with the headers given as name,
// value.
func get(t *testing.T, host, path string, header ...string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://"+host+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return req
}

// through sends the request to host:443 through the egress proxy as task
// auth, trusting the proxy CA, and answers the status and body.
func (p *egressed) through(t *testing.T, auth, host string, req *http.Request) (int, string) {
	t.Helper()
	tn := p.connect(t, auth, host+":443")
	if tn.status != http.StatusOK {
		return tn.status, tn.body
	}
	return send(t, tn.tls(t, host, p.caPool(t)), req)
}

func TestProxy_UnboundHostsTunnel(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil)
	n := p.task(t, "full", "hi")
	for _, tc := range []struct{ hostport, host string }{{"example.test:443", "example.test"}, {"api.github.com:8443", "api.github.com"}} {
		t.Run(tc.hostport, func(t *testing.T) {
			tn := p.connect(t, p.auth(t, n), tc.hostport)
			tc2 := tn.tls(t, tc.host, p.u.Roots())
			leaf := tc2.ConnectionState().PeerCertificates[0]
			if _, err := leaf.Verify(x509.VerifyOptions{DNSName: tc.host, Roots: p.caPool(t)}); err == nil {
				t.Fatal("the certificate presented is the proxy CA's")
			}
			ph := "Bearer outpost:credential:GH_TOKEN"
			if status, body := send(t, tc2, get(t, tc.host, "/tunnelled", "Authorization", ph)); status != http.StatusOK {
				t.Fatalf("GET: %d %q", status, body)
			}
			got := p.u.Requests(tc.host)
			if len(got) == 0 || got[len(got)-1].Path != "/tunnelled" || got[len(got)-1].Header.Get("Authorization") != ph {
				t.Fatalf("%s received %+v, want the placeholder unchanged", tc.host, got)
			}
		})
	}
}

func TestProxy_RefusedConnectsStayRefused(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil)
	if r := p.s.Do(t, http.MethodPatch, "/api/v1/workspaces/web", p.adminKey, map[string]any{
		"models": map[string]any{"reviewer": map[string]any{"model": "claude-haiku-4-5", "provider": "anthropic"}},
	}); r.Status != http.StatusOK {
		t.Fatalf("setting the reviewer: status %d %s", r.Status, r.Body)
	}
	archived := p.task(t, "full", "hi")
	archivedAuth := p.auth(t, archived)
	p.archived(t, archived)
	auto := p.task(t, "auto", "hi")
	if err := os.WriteFile(filepath.Join(p.eng.VolumeDir(containerName(auto)), "home", ".fake-reviewer"), []byte("refuse"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, auth string
		want       int
	}{
		{"no proxy credentials", "", http.StatusProxyAuthRequired},
		{"an archived task's proxy credentials", archivedAuth, http.StatusProxyAuthRequired},
		{"an auto-mode task the reviewer refuses", p.auth(t, auto), http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tn := p.connect(t, tc.auth, "api.github.com:443"); tn.status != tc.want {
				t.Fatalf("CONNECT api.github.com:443: %d %q, want %d", tn.status, tn.body, tc.want)
			}
			if c := p.u.Connections("api.github.com"); c != 0 {
				t.Fatalf("api.github.com got %d connections", c)
			}
		})
	}
}

func TestProxy_PlainHTTPPassesPlaceholders(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil)
	n := p.task(t, "full", "hi")
	conn, err := net.DialTimeout("tcp", p.s.Server().EgressAddr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ph := "outpost:credential:ANTHROPIC_API_KEY"
	head := "GET http://api.anthropic.com/v1/ping HTTP/1.1\r\nHost: api.anthropic.com\r\nX-Api-Key: " + ph +
		"\r\nProxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(p.auth(t, n))) + "\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	got := p.u.Requests("api.anthropic.com")
	if resp.StatusCode != http.StatusOK || len(got) != 1 || got[0].Path != "/v1/ping" || got[0].Header.Get("X-Api-Key") != ph {
		t.Fatalf("status %d; the host received %+v, want the placeholder unchanged", resp.StatusCode, got)
	}
}

func TestProxy_GitLabHosts(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil, servertest.WithOptions(func(o *server.Options) { o.ProxyGitLabHosts = []string{"git.a.test"} }))
	p.s.SetSecret(t, p.memberKey, "/api/v1/me/secrets", "GITLAB_TOKEN", "glpat-gitlab-real")
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, p.s.ProxyCA(), 0o644); err != nil {
		t.Fatal(err)
	}
	command := `curl -sS --fail --cacert ` + ca + ` -H "PRIVATE-TOKEN: $GITLAB_TOKEN" https://git.a.test/api/v4/user https://gitlab.com/api/v4/user`
	prompt, _ := json.Marshal(map[string]string{"command": command})
	p.task(t, "full", "tool Bash "+string(prompt))
	for _, host := range []string{"git.a.test", "gitlab.com"} {
		eventually(t, "the request to "+host, func() bool { return len(p.u.Requests(host)) > 0 })
		if got := p.u.Requests(host)[0]; got.Header.Get("Private-Token") != "glpat-gitlab-real" {
			t.Fatalf("%s received PRIVATE-TOKEN %q", host, got.Header.Get("Private-Token"))
		}
	}
}

// logBuffer is a log destination safe for the server's goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestProxy_LogsNoSecrets(t *testing.T) {
	t.Parallel()
	logs := &logBuffer{}
	p := newEgressed(t, nil,
		servertest.WithLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		servertest.WithOptions(func(o *server.Options) {
			dial := o.EgressDial
			o.EgressDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if strings.HasPrefix(addr, "openrouter.ai:") {
					return nil, errors.New("connection refused")
				}
				return dial(ctx, network, addr)
			}
		}))
	const real, other = "ghp-real-token-value", "other-header-sentinel"
	p.s.SetSecret(t, p.memberKey, "/api/v1/me/secrets", "GH_TOKEN", real)
	n := p.task(t, "full", "hi")
	auth := p.auth(t, n)

	// An unbound host, tunnelled.
	tn := p.connect(t, auth, "example.test:443")
	send(t, tn.tls(t, "example.test", p.u.Roots()), get(t, "example.test", "/", "Authorization", "Bearer outpost:credential:GH_TOKEN", "X-Other", other))
	// A bound host that cannot be reached.
	if tn := p.connect(t, auth, "openrouter.ai:443"); tn.status != http.StatusBadGateway {
		t.Fatalf("CONNECT openrouter.ai: %d %q, want 502", tn.status, tn.body)
	}
	// A substituted request.
	if status, body := p.through(t, auth, "api.github.com", get(t, "api.github.com", "/user",
		"Authorization", "token outpost:credential:GH_TOKEN", "X-Other", other)); status != http.StatusOK {
		t.Fatalf("the substituted request: %d %q", status, body)
	}
	if got := p.u.Requests("api.github.com"); len(got) != 1 || got[0].Header.Get("Authorization") != "token "+real {
		t.Fatalf("api.github.com received %+v", got)
	}
	// A refused request.
	if status, body := p.through(t, auth, "api.github.com", get(t, "api.github.com", "/user",
		"Authorization", "Bearer outpost:credential:ANTHROPIC_API_KEY", "X-Other", other)); status != http.StatusForbidden {
		t.Fatalf("the refused request: %d %q", status, body)
	}

	text := logs.String()
	proxyAuth := base64.StdEncoding.EncodeToString([]byte(auth))
	_, secret, _ := strings.Cut(auth, ":")
	for _, leak := range []string{real, "outpost:credential:", secret, proxyAuth, other} {
		if strings.Contains(text, leak) {
			t.Fatalf("the server's log holds %q", leak)
		}
	}
}

func TestProxy_EndedTasksGetNoCredential(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil)
	p.s.SetSecret(t, p.memberKey, "/api/v1/me/secrets", "GH_TOKEN", "ghp-member-real")

	// A running task's placeholder is replaced.
	live := p.task(t, "full", "hi")
	if status, body := p.through(t, p.auth(t, live), "api.github.com", get(t, "api.github.com", "/user",
		"Authorization", "token outpost:credential:GH_TOKEN")); status != http.StatusOK {
		t.Fatalf("a running task's request: %d %q", status, body)
	}
	if got := p.u.Requests("api.github.com"); len(got) != 1 || got[0].Header.Get("Authorization") != "token ghp-member-real" {
		t.Fatalf("api.github.com received %+v", got)
	}

	// A start that fails at its setup script, after the session's
	// secrets were given.
	p.eng.FailExec(".agents/setup", "the setup script could not run")
	v := p.create(t, p.memberKey, taskBody("web", "hi", map[string]any{"mode": "full"}))
	p.waitState(t, v.Number, "failed")
	p.eng.Clear()
	auth := p.auth(t, v.Number)
	for _, tc := range []struct{ host, header, value, name string }{
		{"api.anthropic.com", "X-Api-Key", "outpost:credential:ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY"},
		{"api.anthropic.com", "X-Api-Key", "outpost:credential:REVIEWER_ANTHROPIC_API_KEY", "REVIEWER_ANTHROPIC_API_KEY"},
		{"api.github.com", "Authorization", "token outpost:credential:GH_TOKEN", "GH_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(p.u.Requests(tc.host))
			status, body := p.through(t, auth, tc.host, get(t, tc.host, "/v1/ping", tc.header, tc.value))
			if want := "credential " + tc.name + " is not for " + tc.host; status != http.StatusForbidden || body != want {
				t.Fatalf("the failed task's request: %d %q, want 403 %q", status, body, want)
			}
			if got := len(p.u.Requests(tc.host)); got != before {
				t.Fatalf("%s received %d requests", tc.host, got-before)
			}
		})
	}
	p.archived(t, v.Number)
	if tn := p.connect(t, auth, "api.anthropic.com:443"); tn.status != http.StatusProxyAuthRequired {
		t.Fatalf("the archived task's CONNECT: %d %q, want 407", tn.status, tn.body)
	}
}

// tokenEndpoint makes u's auth.openai.com the Codex token endpoint: after
// the delay it answers status, and on 200 new tokens, the access token
// numbered by the refresh and valid an hour after now.
func tokenEndpoint(u *intercepttest.Upstream, now func() time.Time, status int, delay time.Duration) {
	var mu sync.Mutex
	refreshes := 0
	u.Handle("auth.openai.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		if status != http.StatusOK {
			http.Error(w, "refused", status)
			return
		}
		mu.Lock()
		refreshes++
		n := refreshes
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  servertest.CodexJWT(map[string]any{"exp": now().Add(time.Hour).Unix(), "jti": fmt.Sprintf("refreshed-%d", n)}),
			"refresh_token": fmt.Sprintf("rotated-%d", n),
			"id_token":      servertest.CodexJWT(map[string]any{"email": servertest.CodexEmail}),
		})
	}))
}

// storedLogin reads the login task n's codex account holds.
func (p *egressed) storedLogin(t *testing.T) string {
	t.Helper()
	var sealed []byte
	if err := p.s.DB().SqlDB.QueryRow(`SELECT sealed FROM outpost_agent_accounts WHERE agent = 'codex' AND kind = 'subscription'`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	b, err := p.s.Vault().Open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// codexBearer sends a request with the CODEX_ACCESS_TOKEN placeholder to
// chatgpt.com as task auth and answers the token chatgpt.com received.
func (p *egressed) codexBearer(t *testing.T, auth string) string {
	t.Helper()
	before := len(p.u.Requests("chatgpt.com"))
	if status, body := p.through(t, auth, "chatgpt.com", get(t, "chatgpt.com", "/backend-api/codex/responses",
		"Authorization", "Bearer outpost:credential:CODEX_ACCESS_TOKEN")); status != http.StatusOK {
		t.Fatalf("the request to chatgpt.com: %d %q", status, body)
	}
	got := p.u.Requests("chatgpt.com")
	if len(got) != before+1 {
		t.Fatalf("chatgpt.com received %d requests, want one", len(got)-before)
	}
	token, _ := strings.CutPrefix(got[len(got)-1].Header.Get("Authorization"), "Bearer ")
	return token
}

func TestProxy_CodexAccessToken(t *testing.T) {
	t.Parallel()
	clock := servertest.NewClock()
	// On a whole second, as a JWT's exp is, so that "5 minutes left" is
	// exactly that.
	clock.Set(clock.Now().Truncate(time.Second))
	p := newEgressed(t, nil, servertest.WithClock(clock))
	tokenEndpoint(p.u, clock.Now, http.StatusOK, 0)
	n, login := p.codexTask(t, servertest.CodexAuthJSON(t, clock.Now().Add(10*time.Minute)), map[string]any{"mode": "full"})
	p.waitState(t, n, "idle")
	auth := p.auth(t, n)

	if got := p.codexBearer(t, auth); got != login.AccessToken || len(p.u.Requests("auth.openai.com")) != 0 {
		t.Fatalf("chatgpt.com received %q with %d refreshes, want the login's token and none", got, len(p.u.Requests("auth.openai.com")))
	}
	clock.Advance(5 * time.Minute)
	if got := p.codexBearer(t, auth); got != login.AccessToken || len(p.u.Requests("auth.openai.com")) != 0 {
		t.Fatalf("with 5 minutes left chatgpt.com received %q with %d refreshes", got, len(p.u.Requests("auth.openai.com")))
	}
	clock.Advance(time.Minute)
	got := p.codexBearer(t, auth)
	refreshed, _ := accounts.ParseAuthJSON([]byte(p.storedLogin(t)))
	if len(p.u.Requests("auth.openai.com")) != 1 || got == login.AccessToken || got != refreshed.AccessToken {
		t.Fatalf("with 4 minutes left chatgpt.com received %q after %d refreshes; the stored token is %q", got, len(p.u.Requests("auth.openai.com")), refreshed.AccessToken)
	}
}

func TestProxy_CodexRefreshFails(t *testing.T) {
	t.Parallel()
	const notice = "could not be refreshed: "
	for _, tc := range []struct {
		name   string
		status int
		delay  time.Duration
		fails  bool
	}{
		{"the endpoint answers 400", http.StatusBadRequest, 0, true},
		// An answer in time leaves the round trip most of the timeout, so a
		// loaded machine does not turn it into a late one.
		{"the endpoint answers too late", http.StatusOK, 1100 * time.Millisecond, true},
		{"the endpoint answers in time", http.StatusOK, 100 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := servertest.NewClock()
			p := newEgressed(t, nil, servertest.WithClock(clock), servertest.WithCodexRefreshTimeout(time.Second))
			tokenEndpoint(p.u, clock.Now, tc.status, tc.delay)
			original := servertest.CodexAuthJSON(t, clock.Now().Add(time.Minute))
			n, login := p.codexTask(t, original, map[string]any{"mode": "full"})
			p.waitState(t, n, "idle")
			auth := p.auth(t, n)
			notices := func() []string {
				var out []string
				for _, e := range ofKind(p.transcript(t, p.memberKey, n), "notice") {
					if text, _ := e.Data["text"].(string); strings.Contains(text, notice) {
						out = append(out, text)
					}
				}
				return out
			}
			if !tc.fails {
				if p.storedLogin(t) == original || len(notices()) != 0 {
					t.Fatalf("the refresh in time: stored login changed %v, notices %q", p.storedLogin(t) != original, notices())
				}
				return
			}
			for range 2 {
				if got := p.codexBearer(t, auth); got != login.AccessToken {
					t.Fatalf("chatgpt.com received %q, want the old token", got)
				}
			}
			got := notices()
			if p.storedLogin(t) != original || len(got) != 1 {
				t.Fatalf("the stored login changed: %v; notices %q, want one", p.storedLogin(t) != original, got)
			}
			if !strings.HasPrefix(got[0], "the ChatGPT login of account ") || !strings.HasSuffix(got[0], "; reconnect the account") {
				t.Fatalf("the notice is %q", got[0])
			}
			clock.Advance(59 * time.Minute)
			p.codexBearer(t, auth)
			if got := notices(); len(got) != 1 {
				t.Fatalf("59 minutes on: notices %q, want still one", got)
			}
			clock.Advance(2 * time.Minute)
			p.codexBearer(t, auth)
			if got := notices(); len(got) != 2 {
				t.Fatalf("61 minutes on: notices %q, want two", got)
			}
		})
	}
}

func TestProxy_AgentCredential(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, agent, kind, model, host, variable, header, scheme string
	}{
		{"claude-code api_key", "claude-code", "api_key", "sonnet", "api.anthropic.com", "ANTHROPIC_API_KEY", "x-api-key", ""},
		{"claude-code subscription", "claude-code", "subscription", "opus", "api.anthropic.com", "CLAUDE_CODE_OAUTH_TOKEN", "Authorization", "Bearer "},
		{"codex api_key, OPENAI_API_KEY", "codex", "api_key", "gpt-5", "api.openai.com", "OPENAI_API_KEY", "Authorization", "Bearer "},
		{"codex api_key, CODEX_API_KEY", "codex", "api_key", "gpt-5", "chatgpt.com", "CODEX_API_KEY", "Authorization", "Bearer "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newEgressed(t, nil)
			_, ownerKey := p.s.MakeMember(t, "own")
			p.s.ConnectAccount(t, ownerKey, tc.agent, tc.kind, "owner-acct")
			bID, bKey := p.s.MakeMember(t, "bea")
			p.s.ConnectAccount(t, bKey, tc.agent, tc.kind, "bea-acct")
			command := `curl -sS -H "` + tc.header + `: ` + tc.scheme + `$` + tc.variable + `" https://` + tc.host + `/v1/ping`
			prompt := "tool " + command
			if tc.agent == "claude-code" {
				b, _ := json.Marshal(map[string]string{"command": command})
				prompt = "tool Bash " + string(b)
			}
			n := p.create(t, ownerKey, map[string]any{"workspace": "web", "agent": tc.agent, "model": tc.model, "prompt": prompt, "mode": "full"}).Number
			p.waitState(t, n, "idle")
			seen := func(i int) string {
				eventually(t, fmt.Sprintf("request %d to %s", i+1, tc.host), func() bool { return len(p.u.Requests(tc.host)) > i })
				return p.u.Requests(tc.host)[i].Header.Get(tc.header)
			}
			if got := seen(0); got != tc.scheme+servertest.AccountCredential("owner-acct") {
				t.Fatalf("%s received %s %q, want the owner's credential", tc.host, tc.header, got)
			}
			// The agent sent the placeholder: the proxy put the credential in.
			rec, err := agenttest.ReadRecord(filepath.Join(p.eng.VolumeDir(containerName(n)), "home"))
			if err != nil || len(rec.Runs) == 0 || rec.Runs[0].Env[tc.variable] != "outpost:credential:"+tc.variable {
				t.Fatalf("the agent ran with %s other than its placeholder (%v)", tc.variable, err)
			}

			// A Driver's turn runs on the Driver's account.
			if r := p.s.Do(t, http.MethodPut, taskPath(n, "grants/"+bID), ownerKey, map[string]any{"role": "driver"}); r.Status != http.StatusOK && r.Status != http.StatusNoContent {
				t.Fatalf("granting b driver: status %d %s", r.Status, r.Body)
			}
			if r := p.s.Do(t, http.MethodPost, taskPath(n, "messages"), bKey, map[string]any{"text": prompt}); r.Status != http.StatusCreated {
				t.Fatalf("b's message: status %d %s", r.Status, r.Body)
			}
			if got := seen(1); got != tc.scheme+servertest.AccountCredential("bea-acct") {
				t.Fatalf("on b's turn %s received %s %q, want b's credential", tc.host, tc.header, got)
			}
		})
	}
}

func TestProxy_ProviderSecrets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scope, name, host, curl, header, want string
	}{
		{"team", "GEMINI_API_KEY", "generativelanguage.googleapis.com", `-H "x-goog-api-key: $GEMINI_API_KEY"`, "X-Goog-Api-Key", "%s"},
		{"member", "GOOGLE_API_KEY", "generativelanguage.googleapis.com", `-H "Authorization: Bearer $GOOGLE_API_KEY"`, "Authorization", "Bearer %s"},
		{"team", "OPENROUTER_API_KEY", "openrouter.ai", `-H "Authorization: Bearer $OPENROUTER_API_KEY"`, "Authorization", "Bearer %s"},
		{"team", "GITHUB_TOKEN", "github.com", `-u "x-access-token:$GITHUB_TOKEN"`, "Authorization", "basic x-access-token:%s"},
		{"member", "GITLAB_TOKEN", "gitlab.com", `-H "PRIVATE-TOKEN: $GITLAB_TOKEN"`, "Private-Token", "%s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newEgressed(t, nil)
			owner := ""
			if tc.scope == "member" {
				owner = p.memberID
			}
			value := "real-" + strings.ToLower(tc.name)
			p.sealSecret(t, tc.scope, owner, tc.name, value, nil)
			b, _ := json.Marshal(map[string]string{"command": "curl -sS " + tc.curl + " https://" + tc.host + "/v1/ping"})
			n := p.create(t, p.memberKey, taskBody("web", "tool Bash "+string(b), map[string]any{"mode": "full"})).Number
			p.waitState(t, n, "idle")
			eventually(t, "the request to "+tc.host, func() bool { return len(p.u.Requests(tc.host)) > 0 })
			got := p.u.Requests(tc.host)[0].Header.Get(tc.header)
			want := fmt.Sprintf(tc.want, value)
			if strings.HasPrefix(tc.want, "basic ") {
				got = basicUser(got)
			}
			if got != want {
				t.Fatalf("%s received %s %q, want the secret's value", tc.host, tc.header, got)
			}
			// The agent sent the placeholder: the proxy put the value in.
			rec, err := agenttest.ReadRecord(filepath.Join(p.eng.VolumeDir(containerName(n)), "home"))
			if err != nil || len(rec.Runs) == 0 || rec.Runs[0].Env[tc.name] != "outpost:credential:"+tc.name {
				t.Fatalf("the agent ran with %s other than its placeholder (%v)", tc.name, err)
			}
		})
	}

	t.Run("resume", func(t *testing.T) {
		t.Parallel()
		p := newEgressed(t, map[string]string{
			resumePath: `curl -s https://api.github.com/user -H "Authorization: token $GH_TOKEN"` + "\n",
		})
		p.sealSecret(t, "member", p.memberID, "GH_TOKEN", "real-gh-token", nil)
		n := p.create(t, p.memberKey, taskBody("web", "hi", map[string]any{"mode": "full"})).Number
		// resume runs before the agent starts: its request is in when the
		// agent first answers.
		p.waitState(t, n, "idle")
		got := p.u.Requests("api.github.com")
		if len(got) == 0 || got[0].Header.Get("Authorization") != "token real-gh-token" {
			t.Fatalf("api.github.com received %d requests, want resume's with the real token", len(got))
		}
	})
}

// basicUser decodes a Basic Authorization as "basic <user>:<password>".
func basicUser(header string) string {
	scheme, encoded, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "basic") {
		return header
	}
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return header
	}
	return "basic " + string(b)
}

// bashTool is the fake agent's prompt that runs the command through its
// Bash tool.
func bashTool(command string) string {
	b, _ := json.Marshal(map[string]string{"command": command})
	return "tool Bash " + string(b)
}

// toolOutput is every tool output of task n's transcript, joined.
func (p *egressed) toolOutput(t *testing.T, n int64) string {
	t.Helper()
	var out []string
	for _, e := range ofKind(p.transcript(t, p.memberKey, n), "tool") {
		out = append(out, fmt.Sprint(e.Data["output"]))
	}
	return strings.Join(out, "\n")
}

func TestProxy_AgentReachesAnthropic(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil)
	key := servertest.AccountCredential("mine")
	n := p.create(t, p.memberKey, taskBody("web",
		bashTool(`env && curl -s https://api.anthropic.com/v1/ping -H "x-api-key: $ANTHROPIC_API_KEY"`), map[string]any{"mode": "full"})).Number
	p.waitState(t, n, "idle")
	got := p.u.Requests("api.anthropic.com")
	if len(got) != 1 || got[0].Header.Get("X-Api-Key") != key {
		t.Fatalf("api.anthropic.com received %d requests, want one with the member's key", len(got))
	}
	out := p.toolOutput(t, n)
	if !strings.Contains(out, "upstream api.anthropic.com") {
		t.Fatalf("the tool's output holds no answer of the provider:\n%s", out)
	}
	if !strings.Contains(out, "ANTHROPIC_API_KEY=outpost:credential:ANTHROPIC_API_KEY") || strings.Contains(out, key) {
		t.Fatal("the tool's printed environment does not hold the placeholder alone")
	}
}

func TestProxy_GitHubSecretRefusedElsewhere(t *testing.T) {
	t.Parallel()
	p := newEgressed(t, nil)
	p.s.SetSecret(t, p.memberKey, "/api/v1/me/secrets", "GH_TOKEN", "real-gh-token")
	n := p.create(t, p.memberKey, taskBody("web",
		bashTool(`curl -s https://api.github.com/user -H "Authorization: token $GH_TOKEN"`)+" ; "+
			bashTool(`curl -s https://api.anthropic.com/v1/ping -H "x-api-key: $GH_TOKEN"`), map[string]any{"mode": "full"})).Number
	p.waitState(t, n, "idle")
	if got := p.u.Requests("api.github.com"); len(got) != 1 || got[0].Header.Get("Authorization") != "token real-gh-token" {
		t.Fatalf("api.github.com received %d requests, want one with the real token", len(got))
	}
	if got := p.u.Requests("api.anthropic.com"); len(got) != 0 {
		t.Fatalf("api.anthropic.com received %d requests, want none", len(got))
	}
	if out := p.toolOutput(t, n); !strings.Contains(out, "credential GH_TOKEN is not for api.anthropic.com") {
		t.Fatalf("the tool's output holds no refusal:\n%s", out)
	}
}

func TestProxy_CodexLoginRefreshedAndUsed(t *testing.T) {
	t.Parallel()
	clock := servertest.NewClock()
	p := newEgressed(t, nil, servertest.WithClock(clock))
	tokenEndpoint(p.u, clock.Now, http.StatusOK, 0)
	// The fake codex agent runs a tool's command as given.
	n, old := p.codexTask(t, servertest.CodexAuthJSON(t, clock.Now().Add(time.Minute)), map[string]any{"mode": "full",
		"prompt": `tool curl -s https://chatgpt.com/backend-api/ping -H "Authorization: Bearer $(sed -n 's/.*"access_token": *"\([^"]*\)".*/\1/p' $HOME/.codex/auth.json)"`})
	p.waitState(t, n, "idle")
	if got := p.u.Requests("auth.openai.com"); len(got) != 1 {
		t.Fatalf("auth.openai.com received %d refreshes, want one", len(got))
	}
	refreshed, err := accounts.ParseAuthJSON([]byte(p.storedLogin(t)))
	if err != nil || refreshed.AccessToken == old.AccessToken {
		t.Fatalf("the stored login was not refreshed (%v)", err)
	}
	got := p.u.Requests("chatgpt.com")
	if len(got) != 1 || got[0].Header.Get("Authorization") != "Bearer "+refreshed.AccessToken {
		t.Fatalf("chatgpt.com received %d requests, want one with the refreshed access token", len(got))
	}
	auth, err := os.ReadFile(filepath.Join(p.eng.VolumeDir(containerName(n)), "home", ".codex", "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{old.AccessToken, old.RefreshToken, old.IDToken, refreshed.AccessToken, refreshed.RefreshToken, refreshed.IDToken} {
		if strings.Contains(string(auth), token) {
			t.Fatal("the container's auth.json holds a real token")
		}
	}
}
