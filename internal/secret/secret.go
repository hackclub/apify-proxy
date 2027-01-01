// Package secret creates API keys and encrypts stored OAuth tokens.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// APIKeyPrefix starts every proxy API key, so leaked keys are easy to find.
const APIKeyPrefix = "apx_"

// Random returns n random bytes as URL-safe text.
func Random(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// NewAPIKey returns a new random key with 256 bits of entropy.
func NewAPIKey() (string, error) {
	r, err := Random(32)
	return APIKeyPrefix + r, err
}

// HashAPIKey returns the SHA-256 of a key. A plain hash is enough because keys
// are random, not chosen by people.
func HashAPIKey(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// Hint returns a short, safe label for a key.
func Hint(key string) string {
	if len(key) < 12 {
		return "..."
	}
	return key[:8] + "..."
}

// Box encrypts small values with AES-256-GCM.
type Box struct{ aead cipher.AEAD }

// NewBox takes a 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, errors.New("encryption key must have 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts a value. The context names where it is stored, so that a value
// copied to another row or column does not decrypt.
func (b *Box) Seal(plain, context string) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, []byte(plain), []byte(context)), nil
}

// Open decrypts a value sealed for the same context.
func (b *Box) Open(sealed []byte, context string) (string, error) {
	if len(sealed) < b.aead.NonceSize() {
		return "", errors.New("encrypted value is corrupt")
	}
	n := b.aead.NonceSize()
	plain, err := b.aead.Open(nil, sealed[:n], sealed[n:], []byte(context))
	if err != nil {
		return "", errors.New("encrypted value is corrupt or the key changed")
	}
	return string(plain), nil
}
