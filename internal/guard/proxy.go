package guard

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agent-fox-dev/outpost/internal/intercept"
)

// EgressTool is the tool name of the calls the egress proxy holds.
const EgressTool = "egress"

// ReceivePackTool is the tool name of the git pushes the egress proxy
// holds; its input is a PrePushInput whose remote is the host.
const ReceivePackTool = "git-receive-pack"

// ProxyRealm is the realm of the proxy's Basic credentials.
const ProxyRealm = `Basic realm="outpost"`

// NoProxy is the sessions' NO_PROXY: the container's own services.
const NoProxy = "localhost,127.0.0.1"

// reviewSlack is how long the proxy waits for a held action past the
// review's timeout, for the review to record what it decided.
const reviewSlack = 5 * time.Second

// ItemSessions are the item sessions the egress proxy serves: Authorize
// reports whether the secret is item n's while a session of it runs, and
// Credential answers its placeholders.
type ItemSessions interface {
	Authorize(ctx context.Context, n int64, secret string) bool
	intercept.Source
}

// Proxy is the egress proxy of the sessions' programs: CONNECT and
// absolute-URI requests, with the Basic credentials t<n>:<proxy_secret>
// of a task that is not archived, or i<n>:<proxy_secret> of an item
// session. A host the task may reach passes; any other is held as a
// network action and passes once it is allowed.
type Proxy struct {
	Handlers *Handlers
	// Dial dials the upstream connections; nil is a net.Dialer's.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Wait is the review's timeout: how long a request waits for it.
	Wait   time.Duration
	Logger *slog.Logger
	// Intercept serves the CONNECTs the check lets through to a host a
	// credential is bound to; nil tunnels every CONNECT.
	Intercept *intercept.Interceptor
	// Items are the item sessions, with the Basic credentials
	// i<n>:<proxy_secret>. They run in full, so every host passes, and the
	// interception answers their placeholders from Items; nil admits none.
	Items ItemSessions

	once      sync.Once
	transport *http.Transport
	done      chan struct{}
	closeOnce sync.Once
}

func (p *Proxy) init() {
	p.once.Do(func() {
		p.transport = &http.Transport{DialContext: p.dial, ResponseHeaderTimeout: 5 * time.Minute, DisableKeepAlives: true}
		p.done = make(chan struct{})
	})
}

func (p *Proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if p.Dial != nil {
		return p.Dial(ctx, network, addr)
	}
	return DialUpstream(ctx, network, addr)
}

// DialUpstream dials an upstream connection of the egress proxy. It runs
// on the server's host, not in the task's container, so it refuses the
// addresses that reach the host itself or the cloud's metadata service:
// loopback, link-local and unspecified ones, after the name resolved.
func DialUpstream(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		if ip = ip.Unmap(); ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return fmt.Errorf("the egress proxy does not reach %s", ip)
		}
		return nil
	}}
	return d.DialContext(ctx, network, addr)
}

func (p *Proxy) log() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

// Close ends the tunnels the proxy holds open.
func (p *Proxy) Close() {
	p.init()
	p.closeOnce.Do(func() { close(p.done) })
}

// ServeHTTP checks the credentials, then the host, then passes the
// request on.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.init()
	ctx := r.Context()
	n, item, ok := p.authorize(ctx, r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", ProxyRealm)
		http.Error(w, "outpost: proxy credentials required", http.StatusProxyAuthRequired)
		return
	}
	host, target, ok := targetOf(r)
	if !ok {
		http.Error(w, "outpost: the proxy takes CONNECT and absolute-URI requests", http.StatusBadRequest)
		return
	}
	if item {
		p.serveItem(w, r, n, host, target)
		return
	}
	allowed, msg, err := p.check(ctx, n, r, host, target)
	switch {
	case err != nil:
		p.log().Warn("egress proxy: checking a request", "task", n, "host", host, "error", err)
		http.Error(w, "outpost: the request could not be checked", http.StatusBadGateway)
		return
	case !allowed:
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		if p.intercepts(host, target) {
			p.intercept(w, r, n, target)
			return
		}
		p.tunnel(w, r, target)
		return
	}
	p.forward(w, r)
}

// serveItem passes item n's request on: an item session runs in full, so
// every host passes, and the interception answers its placeholders from
// the item sessions.
func (p *Proxy) serveItem(w http.ResponseWriter, r *http.Request, n int64, host, target string) {
	if r.Method != http.MethodConnect {
		p.forward(w, r)
		return
	}
	if !p.intercepts(host, target) {
		p.tunnel(w, r, target)
		return
	}
	p.hijack(w, r, func(conn net.Conn) { p.Intercept.ServeConnectFrom(r.Context(), p.Items, n, target, conn) })
}

// intercepts reports whether a CONNECT to target is the interception's:
// a host a credential is bound to, on its port.
func (p *Proxy) intercepts(host, target string) bool {
	if p.Intercept == nil {
		return false
	}
	_, port, _ := net.SplitHostPort(target)
	n, err := strconv.Atoi(port)
	return err == nil && p.Intercept.Bindings.Bound(host, n)
}

// intercept hands task n's CONNECT to target to the interception, which
// answers it, until either side closes the connection or the proxy does.
func (p *Proxy) intercept(w http.ResponseWriter, r *http.Request, n int64, target string) {
	p.hijack(w, r, func(conn net.Conn) { p.Intercept.ServeConnect(r.Context(), n, target, conn) })
}

// hijack takes over the request's connection and has serve answer on it,
// until either side closes it or the proxy does.
func (p *Proxy) hijack(w http.ResponseWriter, r *http.Request, serve func(conn net.Conn)) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "outpost: no tunnel on this connection", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-p.done:
			conn.Close()
		case <-finished:
		}
	}()
	serve(bufferedConn{Conn: conn, r: buf.Reader})
}

// bufferedConn reads first what the server read ahead of the hijack.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// authorize reads the request's credentials: the number of a task that is
// not archived, with its secret, or of an item whose session runs, which
// item reports.
func (p *Proxy) authorize(ctx context.Context, r *http.Request) (n int64, item, ok bool) {
	scheme, encoded, ok := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return 0, false, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return 0, false, false
	}
	user, pass, found := strings.Cut(string(raw), ":")
	if !found || len(user) < 2 || (user[0] != 't' && user[0] != 'i') {
		return 0, false, false
	}
	n, err = strconv.ParseInt(user[1:], 10, 64)
	if err != nil || n <= 0 {
		return 0, false, false
	}
	if user[0] == 'i' {
		return n, true, p.Items != nil && p.Items.Authorize(ctx, n, pass)
	}
	var secret, state string
	if err := p.Handlers.DB.QueryRowContext(ctx, `SELECT proxy_secret, state FROM outpost_tasks WHERE number = ?`, n).
		Scan(&secret, &state); err != nil {
		return 0, false, false
	}
	if secret == "" || state == "archived" || subtle.ConstantTimeCompare([]byte(secret), []byte(pass)) != 1 {
		return 0, false, false
	}
	return n, false, true
}

// targetOf is the request's host, lower case, and its host:port.
func targetOf(r *http.Request) (host, target string, ok bool) {
	if r.Method == http.MethodConnect {
		target = r.Host
		if target == "" && r.URL != nil {
			target = r.URL.Host
		}
	} else {
		if r.URL == nil || !r.URL.IsAbs() || r.URL.Host == "" {
			return "", "", false
		}
		target = r.URL.Host
	}
	h, port, err := net.SplitHostPort(target)
	if err != nil {
		h, port = target, "80"
		if r.Method == http.MethodConnect || (r.URL != nil && r.URL.Scheme == "https") {
			port = "443"
		}
	}
	h = strings.ToLower(strings.Trim(h, "[]"))
	if h == "" {
		return "", "", false
	}
	return h, net.JoinHostPort(h, port), true
}

// check decides whether task n may reach the host: in full or for an
// allowed host at once; otherwise the request is held as a network action
// and waits for the review, at most its timeout. The message is the 403's
// body.
func (p *Proxy) check(ctx context.Context, n int64, r *http.Request, host, target string) (bool, string, error) {
	h := p.Handlers
	turn, mode, err := h.modeOf(ctx, n)
	if err != nil {
		return false, "", err
	}
	if mode == "full" {
		return true, "", nil
	}
	cctx, err := h.context(ctx, n)
	if err != nil {
		return false, "", err
	}
	if MatchHost(host, cctx.Allowed) {
		return true, "", nil
	}
	what := target
	if r.Method != http.MethodConnect {
		what = r.URL.String()
	}
	input, _ := json.Marshal(map[string]string{"method": r.Method, "target": what})
	call := Call{ToolName: EgressTool, ToolInput: input}
	v, fresh, err := h.hold(ctx, n, turn, cctx, call, Action{Kind: KindNetwork, Host: host, Summary: r.Method + " " + what})
	if err != nil {
		return false, "", err
	}
	if fresh && h.Reviewer != nil {
		go h.Reviewer.Review(context.WithoutCancel(ctx), v.ID)
	}
	return p.await(ctx, n, v.ID, host)
}

// CheckPush checks task n's git push through the interception ref by
// ref, as its pre-push hook's call is checked: in full, or when it
// updates nothing but the session's branch, it passes. A push the
// pre-push check or the owner allowed passes once, ref and object alike;
// any other is held as a push action and waits for the review, at most
// its timeout. The answer is the 403's body, "" to pass.
func (p *Proxy) CheckPush(ctx context.Context, n int64, push intercept.Push) (string, error) {
	h := p.Handlers
	turn, mode, err := h.modeOf(ctx, n)
	if err != nil || mode == "full" {
		return "", err
	}
	cctx, err := h.context(ctx, n)
	if err != nil {
		return "", err
	}
	var risky []intercept.RefUpdate
	for _, u := range push.Updates {
		if u.Ref != "refs/heads/"+cctx.Branch || strings.Trim(u.New, "0") == "" {
			risky = append(risky, u)
		}
	}
	what := "push to an unreadable destination"
	if !push.Unreadable {
		if len(risky) == 0 {
			return "", nil
		}
		if ok, err := h.grant(ctx, n, push.Host, risky); err != nil || ok {
			return "", err
		}
		refs := make([]string, len(risky))
		for i, u := range risky {
			refs[i] = u.Ref
		}
		what = "push to " + strings.Join(refs, ", ")
	}
	in := PrePushInput{Remote: push.Host, URL: "https://" + push.Host + push.Path}
	for _, u := range risky {
		in.Refs = append(in.Refs, PrePushRef{LocalSHA: u.New, RemoteRef: u.Ref, RemoteSHA: u.Old})
	}
	input, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	call := Call{ToolName: ReceivePackTool, ToolInput: input}
	v, fresh, err := h.hold(ctx, n, turn, cctx, call, Action{Kind: KindPush, Summary: what + " on " + push.Host})
	if err != nil {
		return "", err
	}
	if fresh && h.Reviewer != nil {
		go h.Reviewer.Review(context.WithoutCancel(ctx), v.ID)
	}
	allowed, msg, err := p.await(ctx, n, v.ID, what)
	if err != nil || !allowed {
		return msg, err
	}
	// The push it allowed is this one: it lets no other through.
	_, err = h.DB.ExecContext(ctx, `UPDATE outpost_guard_actions SET consumed = 1 WHERE id = ?`, v.ID)
	return "", err
}

// await waits for task n's held action id to be decided, at most the
// review's timeout: allowed, or the 403's body saying what is not allowed.
func (p *Proxy) await(ctx context.Context, n int64, id, what string) (bool, string, error) {
	h := p.Handlers
	deadline := time.Now().Add(p.Wait + reviewSlack)
	for {
		var state, request, reason string
		if err := h.DB.QueryRowContext(ctx, `SELECT state, COALESCE(request_id, ''), reason FROM outpost_guard_actions WHERE id = ?`, id).
			Scan(&state, &request, &reason); err != nil {
			return false, "", err
		}
		switch {
		case state == StateAllowed:
			return true, "", nil
		case state == StateAsked && request != "":
			var login string
			if err := h.DB.QueryRowContext(ctx, `SELECT u.username FROM outpost_tasks t JOIN users u ON u.id = t.owner_id WHERE t.number = ?`, n).
				Scan(&login); err != nil {
				return false, "", err
			}
			return false, fmt.Sprintf("outpost: %s is not allowed for task %d; request %s asks %s", what, n, request, login), nil
		case state == StateRefused:
			return false, fmt.Sprintf("outpost: %s is not allowed for task %d: %s", what, n, reason), nil
		case time.Now().After(deadline):
			return false, fmt.Sprintf("outpost: %s is not allowed for task %d: the review did not end", what, n), nil
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// tunnel answers a CONNECT: the upstream connection, then the bytes both
// ways until either side closes or the proxy does.
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request, target string) {
	up, err := p.dial(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "outpost: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "outpost: no tunnel on this connection", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		conn.Close()
		up.Close()
		return
	}
	finished := make(chan struct{}, 2)
	go func() {
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			_, _ = up.Write(b)
		}
		_, _ = io.Copy(up, conn)
		finished <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, up)
		finished <- struct{}{}
	}()
	select {
	case <-finished:
	case <-p.done:
	}
	conn.Close()
	up.Close()
}

// hopHeaders are the headers of one hop, not passed on.
var hopHeaders = []string{"Proxy-Authorization", "Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// forward passes an absolute-URI request on and copies the answer back.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, k := range hopHeaders {
		out.Header.Del(k)
	}
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "outpost: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, k := range hopHeaders {
		resp.Header.Del(k)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// Egress is the running egress proxy.
type Egress struct {
	proxy *Proxy
	srv   *http.Server
	addr  string
}

// ServeEgress binds the proxy to addr and serves it. An address that
// cannot be bound is logged, and the Egress answers ” for its address:
// the server goes on without one.
func ServeEgress(addr string, p *Proxy, logger *slog.Logger) *Egress {
	e := &Egress{proxy: p}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error(fmt.Sprintf("egress proxy: %v; auto sessions get no network", err))
		return e
	}
	e.addr = ln.Addr().String()
	e.srv = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		if err := e.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("egress proxy: " + err.Error())
		}
	}()
	return e
}

// Addr is the address the proxy is bound to; ” when it is not.
func (e *Egress) Addr() string { return e.addr }

// Close stops the proxy and its tunnels.
func (e *Egress) Close() {
	if e.srv != nil {
		_ = e.srv.Close()
	}
	e.proxy.Close()
}

// ProxyURL is task n's proxy URL: its credentials at the proxy's port on
// the host sessions reach the server at.
func ProxyURL(n int64, secret, host, port string) string {
	return fmt.Sprintf("http://t%d:%s@%s", n, secret, net.JoinHostPort(host, port))
}

// proxySecret reads task n's proxy secret.
func proxySecret(ctx context.Context, db *sql.DB, n int64) (string, error) {
	var s string
	err := db.QueryRowContext(ctx, `SELECT proxy_secret FROM outpost_tasks WHERE number = ?`, n).Scan(&s)
	return s, err
}
