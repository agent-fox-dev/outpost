package guard_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/guard"
	"github.com/agent-fox-dev/outpost/internal/intercept"
	"github.com/agent-fox-dev/outpost/internal/intercept/intercepttest"
)

// itemSessions admit item 1 with its secret and hold its credential.
type itemSessions struct{ secret, credential string }

func (s itemSessions) Authorize(_ context.Context, n int64, secret string) bool {
	return n == 1 && secret == s.secret
}

func (s itemSessions) Credential(_ context.Context, n int64, name string) (string, bool) {
	if n != 1 || name != "ANTHROPIC_API_KEY" {
		return "", false
	}
	return s.credential, true
}

// noTasks holds no task's credential.
type noTasks struct{}

func (noTasks) Credential(context.Context, int64, string) (string, bool) { return "", false }

// An item session's programs reach every host through the proxy with the
// item's own credentials, and the interception answers its placeholders
// with the item session's credential.
func TestProxy_ItemSessions(t *testing.T) {
	t.Parallel()
	up := intercepttest.NewUpstream(t, "api.anthropic.com")
	ca, err := intercept.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		target := up.PlainAddr()
		if _, port, _ := net.SplitHostPort(addr); port == "443" {
			target = up.Addr()
		}
		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	items := itemSessions{secret: "item-secret", credential: "sk-ant-the-owners-key"}
	egress := guard.ServeEgress("127.0.0.1:0", &guard.Proxy{
		Handlers: &guard.Handlers{}, Dial: dial, Items: items,
		Intercept: &intercept.Interceptor{CA: ca, Bindings: intercept.NewBindings(nil), Source: noTasks{}, Roots: up.Roots(), Dial: dial},
	}, nil)
	t.Cleanup(egress.Close)
	addr := egress.Addr()

	// A wrong secret, and another item's number, are refused.
	for _, userinfo := range []string{"i1:wrong@", "i2:item-secret@", "i:item-secret@"} {
		resp, err := via("http://" + userinfo + addr).Get("http://h.example/")
		if err != nil {
			t.Fatalf("%s: %v", userinfo, err)
		}
		resp.Body.Close()
		proxyAuth(t, userinfo, resp)
	}

	// Any host passes, held by no review.
	if status, body := get(t, via("http://i1:item-secret@"+addr), "http://h.example/"); status != http.StatusOK || body != "upstream h.example" {
		t.Fatalf("GET through the proxy: %d %q", status, body)
	}

	// A CONNECT to a bound host is intercepted, and its placeholder answered
	// with the item session's credential.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(conn, "CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: api.anthropic.com:443\r\nProxy-Authorization: Basic %s\r\n\r\n",
		base64.StdEncoding.EncodeToString([]byte("i1:item-secret")))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d", resp.StatusCode)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM())
	tc := tls.Client(conn, &tls.Config{RootCAs: pool, ServerName: "api.anthropic.com"})
	req, _ := http.NewRequest(http.MethodGet, "https://api.anthropic.com/v1/ping", nil)
	req.Header.Set("X-Api-Key", intercept.Placeholder("ANTHROPIC_API_KEY"))
	if err := req.Write(tc); err != nil {
		t.Fatal(err)
	}
	answer, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(answer.Body)
	if answer.StatusCode != http.StatusOK || string(body) != "upstream api.anthropic.com" {
		t.Fatalf("GET through the interception: %d %q", answer.StatusCode, body)
	}
	got := up.Requests("api.anthropic.com")
	if len(got) != 1 || got[0].Header.Get("X-Api-Key") != items.credential {
		t.Fatalf("the host received %d requests, the first's key not the item session's credential", len(got))
	}
}
