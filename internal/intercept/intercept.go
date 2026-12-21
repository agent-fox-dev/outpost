package intercept

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// dialTimeout bounds the dial and the TLS handshake to a bound host.
const dialTimeout = 30 * time.Second

// Source gives a task's credentials by variable: the runner, which answers
// nothing for a task that is archived or failed.
type Source interface {
	Credential(ctx context.Context, task int64, name string) (string, bool)
}

// Interceptor serves the CONNECTs the egress proxy let through to a bound
// host: it terminates TLS with a leaf of the CA, replaces the placeholders
// of each request and forwards it to the host over TLS of its own.
type Interceptor struct {
	CA       *CA
	Bindings Bindings
	Source   Source
	// Dial dials the bound host; nil means a plain net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Roots verify the host's certificate; nil means the system's.
	Roots *x509.CertPool
	// Log takes the interception's errors; nil means slog.Default(). It is
	// given hosts and task numbers, never a credential, a placeholder or a
	// header's value.
	Log *slog.Logger
	// Pushes checks the git pushes of a task's connections before they are
	// forwarded; nil checks none.
	Pushes PushCheck
}

func (i *Interceptor) log() *slog.Logger {
	if i.Log != nil {
		return i.Log
	}
	return slog.Default()
}

// ServeConnect serves the CONNECT of the task to hostport on client, the
// hijacked connection the CONNECT came on, and closes it. It first dials
// and verifies the host, answering 502 "upstream <host>: <reason>" when it
// cannot; then it answers 200 and serves each request of the connection
// until either side closes it. Each git push is checked by Pushes first.
func (i *Interceptor) ServeConnect(ctx context.Context, task int64, hostport string, client net.Conn) {
	var check func(Push) (string, error)
	if i.Pushes != nil {
		check = func(p Push) (string, error) { return i.Pushes.CheckPush(ctx, task, p) }
	}
	i.connect(ctx, i.Source, task, hostport, client, check)
}

// ServeConnectFrom serves a CONNECT as ServeConnect does, with the
// credentials of n in src, and checks no push: an item session's, which
// runs in full.
func (i *Interceptor) ServeConnectFrom(ctx context.Context, src Source, n int64, hostport string, client net.Conn) {
	i.connect(ctx, src, n, hostport, client, nil)
}

// connect serves a CONNECT with the credentials of n in src, each git
// push decided by check first; nil checks none.
func (i *Interceptor) connect(ctx context.Context, src Source, n int64, hostport string, client net.Conn, check func(Push) (string, error)) {
	defer client.Close()
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.ToLower(host)
	upstream, err := i.dialHost(ctx, hostport, host)
	if err != nil {
		writeAnswer(client, http.StatusBadGateway, "upstream "+host+": "+err.Error(), true)
		return
	}
	defer upstream.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	leaf, err := i.CA.Leaf(host)
	if err != nil {
		i.log().Error("egress proxy: making a leaf certificate", "host", host, "error", err)
		return
	}
	conn := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{*leaf}, MinVersion: tls.VersionTLS12})
	if err := conn.HandshakeContext(ctx); err != nil {
		return
	}
	defer conn.Close()
	i.serve(ctx, func(name string) (string, bool) { return src.Credential(ctx, n, name) }, check, host, conn, upstream)
}

// dialHost opens TLS to the bound host, verified with the roots.
func (i *Interceptor) dialHost(ctx context.Context, hostport, host string) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	dial := i.Dial
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	raw, err := dial(ctx, "tcp", hostport)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, &tls.Config{ServerName: host, RootCAs: i.Roots, MinVersion: tls.VersionTLS12})
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// serve forwards the requests of the client's connection to the host, one
// at a time, the placeholders answered by lookup and each git push
// decided by check, when there is one. A push it refuses, or cannot
// decide, ends the connection: its pack is never read.
func (i *Interceptor) serve(ctx context.Context, lookup func(name string) (string, bool), check func(Push) (string, error), host string, client, upstream net.Conn) {
	in, back := bufio.NewReader(client), bufio.NewReader(upstream)
	for {
		req, err := http.ReadRequest(in)
		if err != nil {
			return
		}
		var refused *RefusedError
		if err := Substitute(req.Header, host, i.Bindings, lookup); errors.As(err, &refused) {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
			writeAnswer(client, http.StatusForbidden, refused.Error(), req.Close)
			if req.Close {
				return
			}
			continue
		} else if err != nil {
			return
		}
		if check != nil && isPush(req) {
			refusal, err := check(readPush(req, host))
			if err != nil {
				i.log().Warn("egress proxy: checking a push", "host", host, "error", err)
				writeAnswer(client, http.StatusBadGateway, "outpost: the push could not be checked", true)
				return
			}
			if refusal != "" {
				writeAnswer(client, http.StatusForbidden, refusal, true)
				return
			}
		}
		if err := req.Write(upstream); err != nil {
			writeAnswer(client, http.StatusBadGateway, "upstream "+host+": "+err.Error(), true)
			return
		}
		resp, err := http.ReadResponse(back, req)
		// A 1xx answer other than 101 is relayed and the final answer
		// follows it.
		for err == nil && resp.StatusCode >= 100 && resp.StatusCode < 200 && resp.StatusCode != http.StatusSwitchingProtocols {
			if err = resp.Write(client); err != nil {
				return
			}
			resp, err = http.ReadResponse(back, req)
		}
		if err != nil {
			writeAnswer(client, http.StatusBadGateway, "upstream "+host+": "+err.Error(), true)
			return
		}
		// The answer is written as it arrives: a streamed answer streams.
		err = resp.Write(client)
		_ = resp.Body.Close()
		if err != nil || req.Close || resp.Close {
			return
		}
	}
}

// writeAnswer writes a plain-text answer of the status.
func writeAnswer(w io.Writer, status int, body string, closing bool) {
	head := fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %s\r\n",
		status, http.StatusText(status), strconv.Itoa(len(body)))
	if closing {
		head += "Connection: close\r\n"
	}
	_, _ = io.WriteString(w, head+"\r\n"+body)
}
