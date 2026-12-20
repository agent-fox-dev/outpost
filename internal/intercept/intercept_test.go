package intercept_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/intercept"
	"github.com/agent-fox-dev/outpost/internal/intercept/intercepttest"
)

// allVars are the variables of the binding table.
var allVars = []string{
	"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "REVIEWER_ANTHROPIC_API_KEY", "REVIEWER_CLAUDE_CODE_OAUTH_TOKEN",
	"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY",
	"OPENROUTER_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN",
}

// allHosts are the hosts of the binding table.
var allHosts = []string{
	"api.anthropic.com", "api.openai.com", "chatgpt.com", "generativelanguage.googleapis.com", "openrouter.ai",
	"github.com", "api.github.com", "uploads.github.com", "gitlab.com",
}

// realValue is the stored value of the variable in the tests.
func realValue(name string) string { return "real-" + strings.ToLower(name) + "-v4lue" }

// p is the variable's placeholder.
func p(name string) string { return "outpost:credential:" + name }

// mapSource gives task 1 the values it holds.
type mapSource map[string]string

func (m mapSource) Credential(_ context.Context, task int64, name string) (string, bool) {
	if task != 1 {
		return "", false
	}
	v, ok := m[name]
	return v, ok
}

// everyValue is a source holding a value for every variable.
func everyValue() mapSource {
	m := mapSource{}
	for _, v := range allVars {
		m[v] = realValue(v)
	}
	return m
}

type harness struct {
	ic *intercept.Interceptor
	u  *intercepttest.Upstream
	ca *intercept.CA
}

// newHarness is an Interceptor with a fresh CA and the default bindings
// whose Dial sends every host to one Upstream, which Roots trusts.
func newHarness(t *testing.T, src intercept.Source) *harness {
	t.Helper()
	ca, err := intercept.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	u := intercepttest.NewUpstream(t, allHosts...)
	ic := &intercept.Interceptor{
		CA: ca, Bindings: intercept.NewBindings(nil), Source: src, Roots: u.Roots(),
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", u.Addr())
		},
	}
	return &harness{ic: ic, u: u, ca: ca}
}

// conn is the client's end of an intercepted CONNECT.
type conn struct {
	status int
	body   string
	tls    *tls.Conn
	br     *bufio.Reader
}

// connect serves a CONNECT of task 1 to hostport, and on 200 completes
// TLS trusting the CA alone.
func (h *harness) connect(t *testing.T, hostport string) *conn {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ic.ServeConnect(context.Background(), 1, hostport, server)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("ServeConnect did not return after the client closed")
		}
	})
	_ = client.SetDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReader(client)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("reading the CONNECT's answer: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return &conn{status: resp.StatusCode, body: string(b)}
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(h.ca.CertPEM()) {
		t.Fatal("the CA's PEM holds no certificate")
	}
	host, _, _ := net.SplitHostPort(hostport)
	tc := tls.Client(client, &tls.Config{RootCAs: pool, ServerName: host})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("TLS to %s through the interception: %v", host, err)
	}
	return &conn{status: http.StatusOK, tls: tc, br: bufio.NewReader(tc)}
}

// do sends the request on the connection and reads the answer's head.
func (c *conn) do(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	if err := req.Write(c.tls); err != nil {
		t.Fatalf("sending %s %s: %v", req.Method, req.URL, err)
	}
	resp, err := http.ReadResponse(c.br, req)
	if err != nil {
		t.Fatalf("reading the answer to %s %s: %v", req.Method, req.URL, err)
	}
	return resp
}

// request is a request to host with the headers given as name, value.
func request(t *testing.T, method, host, target, body string, header ...string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, "https://"+host+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body == "" {
		req.Body, req.ContentLength = nil, 0
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return req
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInterceptor_BoundHosts(t *testing.T) {
	t.Parallel()
	h := newHarness(t, everyValue())
	for _, host := range allHosts {
		t.Run(host, func(t *testing.T) {
			c := h.connect(t, host+":443")
			if c.status != http.StatusOK {
				t.Fatalf("the CONNECT answered %d %q, want 200", c.status, c.body)
			}
			for _, path := range []string{"/one", "/two"} {
				resp := c.do(t, request(t, http.MethodGet, host, path, ""))
				if body := readAll(t, resp); resp.StatusCode != http.StatusOK || body != "upstream "+host {
					t.Fatalf("GET %s: %d %q", path, resp.StatusCode, body)
				}
			}
			if got := h.u.Requests(host); len(got) != 2 || got[0].Path != "/one" || got[1].Path != "/two" {
				t.Fatalf("the host received %+v, want /one then /two", got)
			}
			leaf := c.tls.ConnectionState().PeerCertificates[0]
			if err := leaf.VerifyHostname(host); err != nil {
				t.Fatalf("the leaf is not for %s: %v", host, err)
			}
			if err := leaf.VerifyHostname("other.test"); err == nil {
				t.Fatal("the leaf verifies for other.test too")
			}
		})
	}
}

func TestInterceptor_UpstreamFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dial func(h *harness, bad *intercepttest.Upstream) func(ctx context.Context, network, addr string) (net.Conn, error)
	}{
		{"refused", func(h *harness, _ *intercepttest.Upstream) func(context.Context, string, string) (net.Conn, error) {
			return func(ctx context.Context, network, addr string) (net.Conn, error) {
				if strings.HasPrefix(addr, "api.anthropic.com:") {
					return nil, errors.New("connection refused")
				}
				var d net.Dialer
				return d.DialContext(ctx, "tcp", h.u.Addr())
			}
		}},
		{"untrusted certificate", func(h *harness, bad *intercepttest.Upstream) func(context.Context, string, string) (net.Conn, error) {
			return func(ctx context.Context, network, addr string) (net.Conn, error) {
				target := h.u.Addr()
				if strings.HasPrefix(addr, "api.anthropic.com:") {
					target = bad.Addr()
				}
				var d net.Dialer
				return d.DialContext(ctx, "tcp", target)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, everyValue())
			bad := intercepttest.NewUpstream(t, "api.anthropic.com")
			h.ic.Dial = tc.dial(h, bad)
			c := h.connect(t, "api.anthropic.com:443")
			if c.status != http.StatusBadGateway || !strings.HasPrefix(c.body, "upstream api.anthropic.com: ") {
				t.Fatalf("the CONNECT answered %d %q, want 502 upstream api.anthropic.com: <reason>", c.status, c.body)
			}
			if got := bad.Requests("api.anthropic.com"); len(got) != 0 {
				t.Fatalf("the untrusted server received %d requests", len(got))
			}
			if c := h.connect(t, "api.openai.com:443"); c.status != http.StatusOK {
				t.Fatalf("a CONNECT to api.openai.com afterwards answered %d %q", c.status, c.body)
			}
		})
	}
}

func TestBindings_GitLabHosts(t *testing.T) {
	t.Parallel()
	b := intercept.NewBindings([]string{"git.a.test"})
	for _, host := range []string{"git.a.test", "gitlab.com"} {
		if !b.Bound(host, 443) {
			t.Fatalf("%s:443 is not bound", host)
		}
		h := http.Header{}
		h.Set("PRIVATE-TOKEN", p("GITLAB_TOKEN"))
		if err := intercept.Substitute(h, host, b, func(string) (string, bool) { return "glpat-real", true }); err != nil || h.Get("Private-Token") != "glpat-real" {
			t.Fatalf("PRIVATE-TOKEN at %s: %q, %v", host, h.Get("Private-Token"), err)
		}
	}
	if b.Bound("other.test", 443) {
		t.Fatal("other.test:443 is bound")
	}
	if b := intercept.NewBindings(nil); b.Bound("git.a.test", 443) {
		t.Fatal("git.a.test:443 is bound without being named")
	}
}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func TestInterceptor_Substitutes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, everyValue())
	for _, host := range allHosts {
		h.u.Handle(host, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Upstream", r.TLS.ServerName)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, "created")
		}))
	}
	for _, tc := range []struct {
		host, header, sent, want string
	}{
		{"api.anthropic.com", "X-Api-Key", p("ANTHROPIC_API_KEY"), realValue("ANTHROPIC_API_KEY")},
		{"api.anthropic.com", "Authorization", "Bearer " + p("CLAUDE_CODE_OAUTH_TOKEN"), "Bearer " + realValue("CLAUDE_CODE_OAUTH_TOKEN")},
		{"api.openai.com", "Authorization", "Bearer " + p("OPENAI_API_KEY"), "Bearer " + realValue("OPENAI_API_KEY")},
		{"chatgpt.com", "Authorization", "Bearer " + p("CODEX_API_KEY"), "Bearer " + realValue("CODEX_API_KEY")},
		{"chatgpt.com", "Authorization", "Bearer " + p("CODEX_ACCESS_TOKEN"), "Bearer " + realValue("CODEX_ACCESS_TOKEN")},
		{"generativelanguage.googleapis.com", "X-Goog-Api-Key", p("GEMINI_API_KEY"), realValue("GEMINI_API_KEY")},
		{"generativelanguage.googleapis.com", "Authorization", "Bearer " + p("GOOGLE_API_KEY"), "Bearer " + realValue("GOOGLE_API_KEY")},
		{"openrouter.ai", "Authorization", "Bearer " + p("OPENROUTER_API_KEY"), "Bearer " + realValue("OPENROUTER_API_KEY")},
		{"api.github.com", "Authorization", "token " + p("GH_TOKEN"), "token " + realValue("GH_TOKEN")},
		{"github.com", "Authorization", basic("x-access-token", p("GITHUB_TOKEN")), basic("x-access-token", realValue("GITHUB_TOKEN"))},
		{"uploads.github.com", "Authorization", "Bearer " + p("GITHUB_TOKEN"), "Bearer " + realValue("GITHUB_TOKEN")},
		{"gitlab.com", "Private-Token", p("GITLAB_TOKEN"), realValue("GITLAB_TOKEN")},
		{"gitlab.com", "Authorization", basic("oauth2", p("GITLAB_TOKEN")), basic("oauth2", realValue("GITLAB_TOKEN"))},
	} {
		t.Run(tc.host+" "+tc.header+" "+strings.Fields(tc.sent)[0], func(t *testing.T) {
			c := h.connect(t, tc.host+":443")
			before := len(h.u.Requests(tc.host))
			resp := c.do(t, request(t, http.MethodPost, tc.host, "/v1/thing?x=1&y=two", `{"a":1}`,
				tc.header, tc.sent, "X-Other", "keep", "Content-Type", "application/json"))
			if body := readAll(t, resp); resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Upstream") != tc.host || body != "created" {
				t.Fatalf("the client got %d, X-Upstream %q, body %q", resp.StatusCode, resp.Header.Get("X-Upstream"), body)
			}
			got := h.u.Requests(tc.host)
			if len(got) != before+1 {
				t.Fatalf("the host received %d requests, want 1", len(got)-before)
			}
			r := got[len(got)-1]
			if r.Header.Get(tc.header) != tc.want {
				t.Fatalf("the host saw %s: %q, want %q", tc.header, r.Header.Get(tc.header), tc.want)
			}
			if r.Method != http.MethodPost || r.Path != "/v1/thing" || r.RawQuery != "x=1&y=two" || r.Header.Get("X-Other") != "keep" ||
				r.Header.Get("Content-Type") != "application/json" || string(r.Body) != `{"a":1}` {
				t.Fatalf("the rest of the request changed: %+v", r)
			}
		})
	}

	t.Run("a streamed answer streams", func(t *testing.T) {
		read := make(chan struct{})
		h.u.Handle("openrouter.ai", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-read:
				fmt.Fprint(w, "data: two\n\n")
			case <-time.After(5 * time.Second):
				fmt.Fprint(w, "data: never read\n\n")
			}
		}))
		c := h.connect(t, "openrouter.ai:443")
		resp := c.do(t, request(t, http.MethodGet, "openrouter.ai", "/stream", "", "Authorization", "Bearer "+p("OPENROUTER_API_KEY")))
		br := bufio.NewReader(resp.Body)
		first, err := br.ReadString('\n')
		if err != nil || first != "data: one\n" {
			t.Fatalf("the first event: %q, %v", first, err)
		}
		close(read)
		rest, _ := io.ReadAll(br)
		if !strings.Contains(string(rest), "data: two") {
			t.Fatalf("the rest of the stream: %q, want the second event sent after the first was read", rest)
		}
	})

	t.Run("the CONNECT's host, not the Host header, is the target", func(t *testing.T) {
		c := h.connect(t, "api.github.com:443")
		before := len(h.u.Requests("api.github.com"))
		req := request(t, http.MethodGet, "api.github.com", "/user", "", "Authorization", "token "+p("GH_TOKEN"))
		req.Host = "evil.test"
		resp := c.do(t, req)
		readAll(t, resp)
		got := h.u.Requests("api.github.com")
		if len(got) != before+1 || got[len(got)-1].Header.Get("Authorization") != "token "+realValue("GH_TOKEN") {
			t.Fatalf("api.github.com received %+v", got[before:])
		}
		if n := len(h.u.Requests("evil.test")); n != 0 || h.u.Connections("evil.test") != 0 {
			t.Fatalf("evil.test received %d requests", n)
		}
	})
}

func TestInterceptor_LeavesOtherPlaces(t *testing.T) {
	t.Parallel()
	h := newHarness(t, everyValue())
	ph, real := p("ANTHROPIC_API_KEY"), realValue("ANTHROPIC_API_KEY")
	for _, tc := range []struct {
		name         string
		target, body string
		header       []string
	}{
		{"a header no binding reads", "/v1/ping", "", []string{"X-Debug", ph}},
		{"the path", "/v1/" + ph, "", nil},
		{"the query", "/v1/ping?k=" + ph, "", nil},
		{"the body", "/v1/ping", `{"k":"` + ph + `"}`, []string{"Content-Type", "application/json"}},
		{"inside a longer x-api-key", "/v1/ping", "", []string{"X-Api-Key", "sk-" + ph}},
		{"inside a longer Bearer credential", "/v1/ping", "", []string{"Authorization", "Bearer x-" + ph}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.connect(t, "api.anthropic.com:443")
			before := len(h.u.Requests("api.anthropic.com"))
			resp := c.do(t, request(t, http.MethodPost, "api.anthropic.com", tc.target, tc.body, tc.header...))
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("the client got %d %q", resp.StatusCode, body)
			}
			got := h.u.Requests("api.anthropic.com")
			if len(got) != before+1 {
				t.Fatalf("the host received %d requests, want 1", len(got)-before)
			}
			r := got[len(got)-1]
			seen := fmt.Sprint(r.Path, "?", r.RawQuery, r.Header, string(r.Body))
			if !strings.Contains(seen, ph) {
				t.Fatalf("the placeholder did not reach the host unchanged: %s", seen)
			}
			if strings.Contains(seen, real) {
				t.Fatalf("the real value reached the host: %s", seen)
			}
		})
	}
}

func TestInterceptor_Refuses(t *testing.T) {
	t.Parallel()
	lacking := everyValue()
	delete(lacking, "GITLAB_TOKEN")
	for _, tc := range []struct {
		name          string
		src           mapSource
		connect, host string
		header        []string
		refusedName   string
	}{
		{"another provider's credential in x-api-key", everyValue(), "api.anthropic.com", "api.anthropic.com",
			[]string{"X-Api-Key", p("GH_TOKEN")}, "GH_TOKEN"},
		{"another provider's credential in Authorization", everyValue(), "api.github.com", "api.github.com",
			[]string{"Authorization", "Bearer " + p("ANTHROPIC_API_KEY")}, "ANTHROPIC_API_KEY"},
		{"a credential the task does not have", lacking, "gitlab.com", "gitlab.com",
			[]string{"Private-Token", p("GITLAB_TOKEN")}, "GITLAB_TOKEN"},
		{"a Host header naming the credential's host", everyValue(), "api.github.com", "api.anthropic.com",
			[]string{"X-Api-Key", p("ANTHROPIC_API_KEY")}, "ANTHROPIC_API_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, tc.src)
			c := h.connect(t, tc.connect+":443")
			req := request(t, http.MethodGet, tc.connect, "/v1/ping", "", tc.header...)
			req.Host = tc.host
			resp := c.do(t, req)
			want := "credential " + tc.refusedName + " is not for " + tc.connect
			if body := readAll(t, resp); resp.StatusCode != http.StatusForbidden || body != want {
				t.Fatalf("the client got %d %q, want 403 %q", resp.StatusCode, body, want)
			}
			for _, host := range allHosts {
				if got := h.u.Requests(host); len(got) != 0 {
					t.Fatalf("%s received %d requests", host, len(got))
				}
			}
		})
	}
}

func TestInterceptor_InformationalAnswers(t *testing.T) {
	t.Parallel()
	h := newHarness(t, everyValue())
	h.u.Handle("api.anthropic.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		fmt.Fprint(w, "final "+r.URL.Path)
	}))
	c := h.connect(t, "api.anthropic.com:443")
	for _, path := range []string{"/one", "/two"} {
		req := request(t, http.MethodGet, "api.anthropic.com", path, "", "X-Api-Key", p("ANTHROPIC_API_KEY"))
		if err := req.Write(c.tls); err != nil {
			t.Fatal(err)
		}
		_ = c.tls.SetReadDeadline(time.Now().Add(5 * time.Second))
		// A 1xx answer is relayed, and the final answer follows it.
		early, err := http.ReadResponse(c.br, req)
		if err != nil || early.StatusCode != http.StatusEarlyHints || early.Header.Get("Link") == "" {
			t.Fatalf("the first answer to %s: %v %v", path, early, err)
		}
		final, err := http.ReadResponse(c.br, req)
		if err != nil {
			t.Fatalf("the final answer to %s: %v", path, err)
		}
		body, _ := io.ReadAll(final.Body)
		if final.StatusCode != http.StatusOK || string(body) != "final "+path {
			t.Fatalf("the final answer to %s: %d %q", path, final.StatusCode, body)
		}
	}
}
