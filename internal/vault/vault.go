// Package vault seals values under the server's secret key: a file of 32
// random bytes in apikit's configuration directory. A sealed value is a
// random 12-byte nonce followed by the value's AES-256-GCM ciphertext.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// KeyFile is the name of the secret key file in the configuration directory.
const KeyFile = "secret.key"

// KeySize is the length of the secret key in bytes (AES-256).
const KeySize = 32

const nonceSize = 12

// ErrCannotOpen is returned by Open for a value it cannot decrypt: one that
// is too short, altered, or sealed under another key.
var ErrCannotOpen = errors.New("sealed value cannot be opened")

// Vault seals and opens values under one secret key.
type Vault struct {
	aead cipher.AEAD
}

// Load returns the Vault of the key file in dir. With no key file it writes
// a new key of 32 random bytes with mode 0600, unless haveSealed says values
// sealed under a key already exist: then it refuses, since a new key would
// not open them. A key file that is not 32 bytes is refused either way. An
// existing key file is never rewritten.
func Load(dir string, haveSealed bool) (*Vault, error) {
	path := filepath.Join(dir, KeyFile)
	key, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if haveSealed {
			return nil, fmt.Errorf("secret key missing: %s", path)
		}
		key, err = create(path)
		if err != nil {
			return nil, err
		}
	case err != nil:
		return nil, fmt.Errorf("reading the secret key: %w", err)
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("secret key %s is not %d bytes", path, KeySize)
	}
	return New(key)
}

// create writes a new random key to path, failing if the file appeared
// meanwhile rather than replacing it.
func create(path string) ([]byte, error) {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generating the secret key: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("creating the secret key: %w", err)
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		// A key file left half written would be read at the next start.
		return nil, fmt.Errorf("writing the secret key: %w", errors.Join(err, os.Remove(path)))
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("writing the secret key: %w", errors.Join(err, os.Remove(path)))
	}
	return key, nil
}

// New returns a Vault under key, which must be 32 bytes.
func New(key []byte) (*Vault, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("secret key is %d bytes, want %d", len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Vault{aead: aead}, nil
}

// Seal encrypts plaintext and returns a random 12-byte nonce followed by the
// ciphertext; two seals of one value differ.
func (v *Vault) Seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, nonceSize, nonceSize+len(plaintext)+v.aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generating a nonce: %w", err)
	}
	return v.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Open decrypts a value Seal returned. A value sealed under another key, or
// altered, returns ErrCannotOpen.
func (v *Vault) Open(sealed []byte) ([]byte, error) {
	if len(sealed) < nonceSize+v.aead.Overhead() {
		return nil, ErrCannotOpen
	}
	plaintext, err := v.aead.Open(nil, sealed[:nonceSize], sealed[nonceSize:], nil)
	if err != nil {
		return nil, ErrCannotOpen
	}
	return plaintext, nil
}
