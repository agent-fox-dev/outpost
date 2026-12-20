// Package intercepttest serves stand-ins for the providers' hosts: one TLS
// listener that presents, by the TLS server name, a certificate of its own
// test CA for any host, and one plain-HTTP listener. It records every
// request with the server name it arrived on.
package intercepttest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Recorded is a request an Upstream received.
type Recorded struct {
	// ServerName is the TLS server name the request arrived on, or the
	// Host header's host name for a plain-HTTP request.
	ServerName string
	Method     string
	Path       string
	RawQuery   string
	Host       string
	Header     http.Header
	Body       []byte
}

// Upstream is the stand-in for every host a test names.
type Upstream struct {
	tls, plain *http.Server
	tlsAddr    string
	plainAddr  string
	roots      *x509.CertPool
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey

	mu       sync.Mutex
	certs    map[string]*tls.Certificate
	requests map[string][]Recorded
	conns    map[string]int
	handlers map[string]http.Handler
}

// NewUpstream starts an Upstream, stopped when the test ends. hosts are
// the hosts it serves; any other is served the same way, so they only
// document the test.
func NewUpstream(t testing.TB, hosts ...string) *Upstream {
	t.Helper()
	_ = hosts
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "intercepttest CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	u := &Upstream{
		roots: x509.NewCertPool(), caCert: ca, caKey: key,
		certs: map[string]*tls.Certificate{}, requests: map[string][]Recorded{},
		conns: map[string]int{}, handlers: map[string]http.Handler{},
	}
	u.roots.AddCert(ca)

	tl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u.tlsAddr, u.plainAddr = tl.Addr().String(), pl.Addr().String()
	u.tls = &http.Server{Handler: http.HandlerFunc(u.serve), TLSConfig: &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			u.mu.Lock()
			u.conns[strings.ToLower(hello.ServerName)]++
			u.mu.Unlock()
			return nil, nil
		},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			return u.cert(hello.ServerName)
		},
		NextProtos: []string{"http/1.1"},
	}}
	u.plain = &http.Server{Handler: http.HandlerFunc(u.serve)}
	go func() { _ = u.tls.Serve(tls.NewListener(tl, u.tls.TLSConfig)) }()
	go func() { _ = u.plain.Serve(pl) }()
	t.Cleanup(func() {
		_ = u.tls.Close()
		_ = u.plain.Close()
	})
	return u
}

// cert is the Upstream's certificate for host, made on first use.
func (u *Upstream) cert(host string) (*tls.Certificate, error) {
	host = strings.ToLower(host)
	u.mu.Lock()
	defer u.mu.Unlock()
	if c, ok := u.certs[host]; ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.DNSNames, tmpl.IPAddresses = nil, []net.IP{ip}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, u.caCert, &key.PublicKey, u.caKey)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	u.certs[host] = c
	return c, nil
}

// serve records the request, then answers it with the host's handler, by
// default 200 with the header X-Upstream and the body "upstream <host>".
func (u *Upstream) serve(w http.ResponseWriter, r *http.Request) {
	name := r.Host
	if r.TLS != nil {
		name = r.TLS.ServerName
	} else if h, _, err := net.SplitHostPort(name); err == nil {
		name = h
	}
	name = strings.ToLower(name)
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.requests[name] = append(u.requests[name], Recorded{
		ServerName: name, Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
		Host: r.Host, Header: r.Header.Clone(), Body: body,
	})
	h := u.handlers[name]
	u.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(body))
	if h != nil {
		h.ServeHTTP(w, r)
		return
	}
	w.Header().Set("X-Upstream", name)
	fmt.Fprintf(w, "upstream %s", name)
}

// Addr is the TLS listener's address.
func (u *Upstream) Addr() string { return u.tlsAddr }

// PlainAddr is the plain-HTTP listener's address.
func (u *Upstream) PlainAddr() string { return u.plainAddr }

// Roots trusts the Upstream's certificates.
func (u *Upstream) Roots() *x509.CertPool { return u.roots }

// Requests are the requests received for host, oldest first.
func (u *Upstream) Requests(host string) []Recorded {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]Recorded(nil), u.requests[strings.ToLower(host)]...)
}

// Connections counts the TLS handshakes begun for host.
func (u *Upstream) Connections(host string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.conns[strings.ToLower(host)]
}

// Handle makes h answer the requests for host.
func (u *Upstream) Handle(host string, h http.Handler) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.handlers[strings.ToLower(host)] = h
}
