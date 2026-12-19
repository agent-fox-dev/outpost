package vault_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/vault"
)

func TestSeal_IsAESGCMUnderTheKeyFile(t *testing.T) {
	dir := t.TempDir()
	v, err := vault.Load(dir, false)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	key, err := os.ReadFile(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatalf("reading the key file: %v", err)
	}

	plaintext := []byte("sk-ant-a credential worth keeping")
	s1, err := v.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	s2, err := v.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Equal(s1, s2) {
		t.Fatalf("two seals of one value are equal: %x", s1)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher on the key file: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	if len(s1) < 12 {
		t.Fatalf("sealed value is %d bytes, shorter than a 12-byte nonce", len(s1))
	}
	got, err := gcm.Open(nil, s1[:12], s1[12:], nil)
	if err != nil {
		t.Fatalf("AES-256-GCM under the key file with the first 12 bytes as nonce does not open the sealed value: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypted %q, want %q", got, plaintext)
	}

	opened, err := v.Open(s1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(opened, plaintext) {
		t.Fatalf("Open = %q, want %q", opened, plaintext)
	}

	other, err := vault.Load(t.TempDir(), false)
	if err != nil {
		t.Fatalf("Load of another directory: %v", err)
	}
	if got, err := other.Open(s1); err == nil {
		t.Fatalf("a vault under another key opened the sealed value to %q", got)
	}
}
