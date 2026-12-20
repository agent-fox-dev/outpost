package intercept_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestCA_CreatedOnceAndSealed(t *testing.T) {
	t.Parallel()
	configDir, dataDir := t.TempDir(), t.TempDir()
	s := servertest.New(t, servertest.WithDirs(configDir, dataDir))
	first := s.ProxyCA()
	block, _ := pem.Decode(first)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("ProxyCA is not a PEM certificate: %q", first)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() || !cert.IsCA {
		t.Fatalf("the CA is %T on %v, IsCA %v; want an ECDSA P-256 CA", cert.PublicKey, pub, cert.IsCA)
	}
	if want := time.Now().AddDate(10, 0, 0); cert.NotAfter.Before(want.Add(-24*time.Hour)) || cert.NotAfter.After(want.Add(24*time.Hour)) {
		t.Fatalf("the CA is valid until %v, want about %v", cert.NotAfter, want)
	}

	var sealed []byte
	if err := s.DB().SqlDB.QueryRow(`SELECT sealed_key FROM outpost_proxy_ca`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParsePKCS8PrivateKey(sealed); err == nil {
		t.Fatal("the stored key parses as PKCS #8 without the vault")
	}
	if _, err := x509.ParseECPrivateKey(sealed); err == nil {
		t.Fatal("the stored key parses as an EC key without the vault")
	}
	opened, err := s.Vault().Open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.ParsePKCS8PrivateKey(opened)
	if err != nil {
		t.Fatalf("the opened key is not PKCS #8: %v", err)
	}
	if k, ok := key.(*ecdsa.PrivateKey); !ok || !k.PublicKey.Equal(pub) {
		t.Fatal("the stored key is not the certificate's")
	}

	again := s.Restart(t, servertest.WithDirs(configDir, dataDir))
	if !bytes.Equal(again.ProxyCA(), first) {
		t.Fatal("the CA changed across a restart")
	}
}
