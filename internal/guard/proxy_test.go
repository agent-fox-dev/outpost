package guard_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/guard"
	"github.com/agent-fox-dev/outpost/internal/server"
)

// upstream is where the proxy's dials go: a TLS server for port 443, an
// HTTP server otherwise, each answering "<scheme> <host>"; dials counts
// the connections made.
type upstream struct {
	dials atomic.Int64
	tls   *httptest.Server
	plain *httptest.Server
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	u.tls = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "tls %s", r.Host) }))
	u.plain = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "plain %s", r.Host) }))
	t.Cleanup(u.tls.Close)
	t.Cleanup(u.plain.Close)
	return u
}

// dial is the server's EgressDial.
func (u *upstream) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	u.dials.Add(1)
	target := u.plain.Listener.Addr().String()
	if _, port, _ := net.SplitHostPort(addr); port == "443" {
		target = u.tls.Listener.Addr().String()
	}
	return (&net.Dialer{}).DialContext(ctx, network, target)
}

// agentEnv is the environment of task n's agent process.
func (g *guarded) agentEnv(t *testing.T, n int64) map[string]string {
	t.Helper()
	var env map[string]string
	eventually(t, "the agent's exec", func() bool {
		for _, e := range execsOf(g, n) {
			if len(e.Cmd) > 0 && e.Cmd[0] == "claude" && flag(e.Cmd, "--input-format") == "stream-json" {
				env = e.Env
			}
		}
		return env != nil
	})
	return env
}

// via is a client whose requests go through the proxy URL.
func via(proxy string) *http.Client {
	u, _ := url.Parse(proxy)
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true,
	}}
}

// get GETs the URL through the client and answers the status and body.
func get(t *testing.T, c *http.Client, target string) (int, string) {
	t.Helper()
	resp, err := c.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// networkActions counts task n's network actions for the host.
func (g *guarded) networkActions(t *testing.T, n int64, host string) (count int, id string) {
	t.Helper()
	if err := g.DB().SqlDB.QueryRow(`SELECT COUNT(*), COALESCE(MAX(id), '') FROM outpost_guard_actions
		WHERE task_number = ? AND kind = 'network' AND host = ?`, n, host).Scan(&count, &id); err != nil {
		t.Fatal(err)
	}
	return count, id
}

func TestProxy(t *testing.T) {
	t.Parallel()
	up := newUpstream(t)
	g := newGuarded(t, func(o *server.Options) { o.EgressDial = up.dial })
	n, _ := g.task(t, nil)
	addr := g.Server.Server().EgressAddr()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("EgressAddr %q: %v", addr, err)
	}
	var secret string
	if err := g.DB().SqlDB.QueryRow(`SELECT proxy_secret FROM outpost_tasks WHERE number = ?`, n).Scan(&secret); err != nil || secret == "" {
		t.Fatalf("the task's proxy secret %q: %v", secret, err)
	}
	env := g.agentEnv(t, n)
	want := fmt.Sprintf("http://t%d:%s@127.0.0.1:%s", n, secret, port)
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if env[k] != want {
			t.Fatalf("the agent's %s %q, want %q", k, env[k], want)
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if env[k] != "localhost,127.0.0.1" {
			t.Fatalf("the agent's %s %q, want localhost,127.0.0.1", k, env[k])
		}
	}
	c := via(want)

	// An allowed host passes, through a tunnel.
	if status, body := get(t, c, "https://h.example/"); status != http.StatusOK || body != "tls h.example" {
		t.Fatalf("CONNECT h.example:443: %d %q", status, body)
	}

	// Another host waits for the reviewer; refused, the owner is asked.
	g.setReviewer(t, n, "refuse")
	status, body := get(t, c, "http://allowed-later.example/")
	_, id := g.networkActions(t, n, "allowed-later.example")
	req, _ := g.requestOf(t, n, id)
	if want := fmt.Sprintf("outpost: allowed-later.example is not allowed for task %d; request %s asks ada", n, req); status != http.StatusForbidden || strings.TrimSpace(body) != want {
		t.Fatalf("a refused host: %d %q, want 403 %q", status, body, want)
	}
	asked := false
	for _, ev := range g.guardEvents(t, n) {
		asked = asked || (ev["id"] == id && ev["state"] == "asked")
	}
	if !asked {
		t.Fatal("the 403 came before the reviewer answered")
	}
	g.answer(t, req, "yes")
	if status, body := get(t, c, "http://allowed-later.example/"); status != http.StatusOK || body != "plain allowed-later.example" {
		t.Fatalf("the host the owner allowed: %d %q", status, body)
	}

	// The reviewer allowing passes a new host on the first try.
	g.setReviewer(t, n, "allow")
	if status, body := get(t, c, "http://reviewed.example/"); status != http.StatusOK || body != "plain reviewed.example" {
		t.Fatalf("a host the reviewer allows: %d %q", status, body)
	}

	// The review's timeout bounds the wait.
	g.setReviewer(t, n, "allow-after 0.9s")
	if status, _ := get(t, c, "http://slow.example/"); status != http.StatusOK {
		t.Fatalf("a reviewer answering in 0.9 s: %d, want 200", status)
	}
	g.setReviewer(t, n, "hang")
	start := time.Now()
	status, _ = get(t, c, "http://hang.example/")
	if took := time.Since(start); status != http.StatusForbidden || took < time.Second {
		t.Fatalf("a reviewer never answering: %d after %v, want 403 after the 1 s timeout", status, took)
	}

	// Requests to a host whose action is undecided wait on that action.
	var wg sync.WaitGroup
	bodies := make([]string, 3)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.Get("http://many.example/")
			if err != nil {
				bodies[i] = err.Error()
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			bodies[i] = fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}()
	}
	wg.Wait()
	count, id := g.networkActions(t, n, "many.example")
	var requests int
	if err := g.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_asks WHERE source = ?`, "guard:"+id).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if count != 1 || requests != 1 || bodies[0] != bodies[1] || bodies[1] != bodies[2] || !strings.HasPrefix(bodies[0], "403 ") {
		t.Fatalf("three requests to one host: %d actions, %d requests, answers %q", count, requests, bodies)
	}

	// A host the reviewer allowed at the hook is the task's from then on.
	g.setReviewer(t, n, "allow")
	mark := len(g.guardEvents(t, n))
	g.send(t, n, bashCall("curl -s -o /dev/null https://new.example/ || true"))
	held := g.eventFrom(t, n, mark, map[string]any{"kind": "network", "state": "held"})
	g.eventWith(t, n, map[string]any{"id": held["id"], "state": "allowed", "by": "reviewer"})
	g.WaitState(t, n, "idle")
	if status, _ := get(t, c, "http://new.example/"); status != http.StatusOK {
		t.Fatalf("a host allowed at the hook: %d", status)
	}
	if count, _ := g.networkActions(t, n, "new.example"); count != 1 {
		t.Fatalf("new.example has %d network actions, want the hook's alone", count)
	}

	// The hub's hosts: a github workspace allows github.com and api.github.com.
	if _, err := g.DB().SqlDB.Exec(`UPDATE outpost_workspaces SET hub = 'github', repo = 'https://github.com/o/r.git',
		hub_url = 'https://api.github.com' WHERE name = ?`, g.Workspace); err != nil {
		t.Fatal(err)
	}
	g.setReviewer(t, n, "hang")
	for _, host := range []string{"github.com", "api.github.com"} {
		if status, body := get(t, c, "https://"+host+"/"); status != http.StatusOK || body != "tls "+host {
			t.Fatalf("a github workspace's %s: %d %q", host, status, body)
		}
	}

	// In full every host passes, from the next turn.
	if r := g.Do(t, http.MethodPatch, "/api/v1/tasks/"+itoa(n), g.A.Key, map[string]any{"mode": "full"}); r.Status != http.StatusOK {
		t.Fatalf("setting mode full: status %d %s", r.Status, r.Body)
	}
	if status, _ := get(t, c, "http://later.example/"); status != http.StatusForbidden {
		t.Fatalf("a host before the full turn: %d, want 403", status)
	}
	g.send(t, n, "say 1")
	eventually(t, "a turn in full", func() bool {
		var mode string
		_ = g.DB().SqlDB.QueryRow(`SELECT turn_mode FROM outpost_tasks WHERE number = ?`, n).Scan(&mode)
		return mode == "full"
	})
	if status, body := get(t, c, "http://anything.example/"); status != http.StatusOK || body != "plain anything.example" {
		t.Fatalf("a host in full: %d %q", status, body)
	}
}

func TestProxy_InTime(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		after time.Duration
		want  bool
	}{{59 * time.Second, true}, {60 * time.Second, true}, {61 * time.Second, false}} {
		if got := guard.InTime(start, start.Add(tc.after), 60*time.Second); got != tc.want {
			t.Errorf("InTime after %v: %v, want %v", tc.after, got, tc.want)
		}
	}
}

// proxyAuth asserts a 407 asking for Basic credentials.
func proxyAuth(t *testing.T, what string, resp *http.Response) {
	t.Helper()
	if resp.StatusCode != http.StatusProxyAuthRequired || resp.Header.Get("Proxy-Authenticate") != `Basic realm="outpost"` {
		t.Fatalf("%s: %d with Proxy-Authenticate %q, want 407 with Basic realm=\"outpost\"", what, resp.StatusCode, resp.Header.Get("Proxy-Authenticate"))
	}
}

func TestProxy_Credentials(t *testing.T) {
	t.Parallel()
	up := newUpstream(t)
	g := newGuarded(t, func(o *server.Options) { o.EgressDial = up.dial })
	one, _ := g.task(t, nil)
	two, _ := g.task(t, nil)
	secret := func(n int64) string {
		var s string
		if err := g.DB().SqlDB.QueryRow(`SELECT proxy_secret FROM outpost_tasks WHERE number = ?`, n).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	addr := g.Server.Server().EgressAddr()
	request := func(what, userinfo string) {
		t.Helper()
		c := via("http://" + userinfo + addr)
		resp, err := c.Get("http://h.example/")
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		resp.Body.Close()
		proxyAuth(t, what, resp)
	}
	request("no credentials", "")
	request("a wrong secret", fmt.Sprintf("t%d:%s@", one, strings.Repeat("0", len(secret(one)))))
	request("another task's secret", fmt.Sprintf("t%d:%s@", one, secret(two)))

	// A tunnel asked for without credentials is refused the same way.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "CONNECT h.example:443 HTTP/1.1\r\nHost: h.example:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	proxyAuth(t, "CONNECT without credentials", resp)

	if r := g.Do(t, http.MethodPost, "/api/v1/tasks/"+itoa(two)+"/archive", g.A.Key, nil); r.Status/100 != 2 {
		t.Fatalf("archiving task %d: status %d %s", two, r.Status, r.Body)
	}
	g.WaitState(t, two, "archived")
	request("an archived task's credentials", fmt.Sprintf("t%d:%s@", two, secret(two)))
	if d := up.dials.Load(); d != 0 {
		t.Fatalf("the upstream got %d connections, want none", d)
	}
}

// syncBuffer is a log destination safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestProxy_BindFails(t *testing.T) {
	t.Parallel()
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	var logs syncBuffer
	g := newGuarded(t, func(o *server.Options) {
		o.EgressAddr = taken.Addr().String()
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	if got := g.Server.Server().EgressAddr(); got != "" {
		t.Fatalf("EgressAddr %q, want '' when it cannot be bound", got)
	}
	if out := logs.String(); !strings.Contains(out, "egress proxy: ") || !strings.Contains(out, "; auto sessions get no network") {
		t.Fatalf("the logs %q do not say the proxy failed", out)
	}
	n, _ := g.task(t, nil)
	var secret string
	if err := g.DB().SqlDB.QueryRow(`SELECT proxy_secret FROM outpost_tasks WHERE number = ?`, n).Scan(&secret); err != nil {
		t.Fatal(err)
	}
	if got, want := g.agentEnv(t, n)["HTTP_PROXY"], fmt.Sprintf("http://t%d:%s@%s", n, secret, taken.Addr().String()); got != want {
		t.Fatalf("HTTP_PROXY %q, want the configured address: %q", got, want)
	}
}
