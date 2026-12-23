// Package vault holds the server key and everything that depends on it: sealing
// account files, deriving anonymous account ids, and writing private files.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	keySize     = 32
	formatV1    = byte(1)
	accountIDLn = 16
)

// Vault seals data and derives account ids from one master key.
type Vault struct {
	aead  cipher.AEAD
	idKey []byte
}

// New builds a Vault from a 32-byte master key.
func New(master []byte) (*Vault, error) {
	if len(master) != keySize {
		return nil, fmt.Errorf("vault: key must be %d bytes, got %d", keySize, len(master))
	}
	sealKey, err := hkdf.Key(sha256.New, master, nil, "yandex-mcp seal", keySize)
	if err != nil {
		return nil, err
	}
	idKey, err := hkdf.Key(sha256.New, master, nil, "yandex-mcp account-id", keySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(sealKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Vault{aead: aead, idKey: idKey}, nil
}

// KeyRemedy is what to tell a person whose key file cannot be used.
const KeyRemedy = "put back the key the saved accounts were made with, or, only if no account was ever saved, " +
	"write a new one of 64 hex characters (openssl rand -hex 32): a new key cannot read saved accounts, " +
	"and the guard of an unfinished order would go with them"

// LoadKeyFile reads a master key written as 64 hex characters or base64.
// Errors describe the problem and never include the file's content.
func LoadKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("vault: reading key file: %w", err)
	}
	bad := func(format string, args ...any) error {
		return fmt.Errorf("vault: the key file %s (YANDEX_MCP_KEY_FILE) %s: %s", path, fmt.Sprintf(format, args...), KeyRemedy)
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, bad("is empty")
	}
	if key, err := hex.DecodeString(text); err == nil {
		if len(key) != keySize {
			return nil, bad("holds %d bytes, not %d", len(key), keySize)
		}
		return key, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(text); err == nil {
			if len(key) != keySize {
				return nil, bad("holds %d bytes, not %d", len(key), keySize)
			}
			return key, nil
		}
	}
	return nil, bad("is neither hex nor base64")
}

// OpenKeyFile loads the key file and builds a Vault from it.
func OpenKeyFile(path string) (*Vault, error) {
	key, err := LoadKeyFile(path)
	if err != nil {
		return nil, err
	}
	return New(key)
}

// GenerateKeyFile writes a new random key as hex, mode 0600, and refuses to
// replace an existing file.
func GenerateKeyFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("vault: key file already exists, not overwriting: %w", err)
	}
	if err != nil {
		return err
	}
	// A half-written key file would make a retry fail with "already exists".
	fail := func(err error) error {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// Seal encrypts plaintext, binding it to additionalData. The result is
// version byte, nonce, then ciphertext.
func (v *Vault) Seal(plaintext, additionalData []byte) ([]byte, error) {
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{formatV1}, nonce...)
	return v.aead.Seal(out, nonce, plaintext, additionalData), nil
}

// Open reverses Seal. It fails on any change to the data or on different
// additionalData.
func (v *Vault) Open(sealed, additionalData []byte) ([]byte, error) {
	n := v.aead.NonceSize()
	if len(sealed) < 1+n+v.aead.Overhead() || sealed[0] != formatV1 {
		return nil, errors.New("vault: not a sealed file")
	}
	plain, err := v.aead.Open(nil, sealed[1:1+n], sealed[1+n:], additionalData)
	if err != nil {
		return nil, errors.New("vault: cannot open sealed data")
	}
	return plain, nil
}

// AccountID is a short stable id for an email that cannot be guessed without the key.
func (v *Vault) AccountID(email string) string {
	m := hmac.New(sha256.New, v.idKey)
	m.Write([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(m.Sum(nil))[:accountIDLn]
}
