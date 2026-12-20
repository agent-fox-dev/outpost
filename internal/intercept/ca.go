// Package intercept terminates TLS for the hosts a credential is bound to,
// with a leaf certificate of Outpost's own CA, and puts the task's
// credentials in place of their placeholders in the requests it forwards.
package intercept

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/vault"
)

// The CA is valid 10 years; a leaf leafValidity.
const leafValidity = 30 * 24 * time.Hour

// CA is Outpost's proxy CA: a client that trusts it accepts the leaf the
// proxy presents for a bound host.
type CA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

// NewCA makes a CA stored nowhere: an ECDSA P-256 certificate valid 10
// years.
func NewCA() (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "Outpost egress proxy CA", Organization: []string{"Outpost"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return newCA(der, key)
}

// newCA is the CA of the certificate der and its key.
func newCA(der []byte, key *ecdsa.PrivateKey) (*CA, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &CA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		leaves: map[string]*tls.Certificate{}}, nil
}

// LoadCA loads the CA stored in outpost_proxy_ca, opening its key with the
// vault; on the first start it creates one and stores its key sealed, in
// PKCS #8 DER.
func LoadCA(ctx context.Context, db *sql.DB, v *vault.Vault) (*CA, error) {
	var der, sealed []byte
	err := db.QueryRowContext(ctx, `SELECT cert, sealed_key FROM outpost_proxy_ca WHERE id = 1`).Scan(&der, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		ca, err := NewCA()
		if err != nil {
			return nil, fmt.Errorf("creating the proxy CA: %w", err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(ca.key)
		if err != nil {
			return nil, err
		}
		if sealed, err = v.Seal(pkcs8); err != nil {
			return nil, err
		}
		// A concurrent first start keeps the CA stored first.
		if _, err := db.ExecContext(ctx, `INSERT INTO outpost_proxy_ca (id, cert, sealed_key, created_at) VALUES (1, ?, ?, ?)
			ON CONFLICT (id) DO NOTHING`, ca.cert.Raw, sealed, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return nil, fmt.Errorf("storing the proxy CA: %w", err)
		}
		return LoadCA(ctx, db, v)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the proxy CA: %w", err)
	}
	pkcs8, err := v.Open(sealed)
	if err != nil {
		return nil, fmt.Errorf("opening the proxy CA's key: %w", err)
	}
	key, err := x509.ParsePKCS8PrivateKey(pkcs8)
	if err != nil {
		return nil, fmt.Errorf("reading the proxy CA's key: %w", err)
	}
	ec, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("the proxy CA's key is not ECDSA")
	}
	return newCA(der, ec)
}

// CertPEM is the CA certificate in PEM.
func (c *CA) CertPEM() []byte { return append([]byte(nil), c.pem...) }

// Leaf is a certificate for host signed by the CA, made once per host and
// made again when it nears its end.
func (c *CA) Leaf(host string) (*tls.Certificate, error) {
	host = strings.ToLower(host)
	c.mu.Lock()
	defer c.mu.Unlock()
	if l, ok := c.leaves[host]; ok && time.Until(l.Leaf.NotAfter) > 24*time.Hour {
		return l, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	notAfter := now.Add(leafValidity)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	l := &tls.Certificate{Certificate: [][]byte{der, c.cert.Raw}, PrivateKey: key, Leaf: leaf}
	c.leaves[host] = l
	return l, nil
}

// serial is a random 128-bit serial number.
func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		panic(err)
	}
	return n
}
