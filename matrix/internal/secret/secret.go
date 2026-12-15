// SPDX-License-Identifier: AGPL-3.0-or-later

// Package secret seals the gateway's stored credentials (Matrix access
// tokens) with AES-256-GCM under a key that lives outside the store, and
// derives per-account keys (the crypto store's pickle keys) from it.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Box seals and opens short secrets.
type Box struct {
	aead cipher.AEAD
	key  []byte
}

// New makes a Box from a 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secret: key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead, key: append([]byte(nil), key...)}, nil
}

// Parse makes a Box from a base64 (standard or URL, padded or not) key.
func Parse(s string) (*Box, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if k, err := enc.DecodeString(s); err == nil {
			return New(k)
		}
	}
	return nil, errors.New("secret: key is not base64")
}

// NewKey returns a fresh random key, base64 encoded, for configuration.
func NewKey() string {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(k)
}

// Seal encrypts plain, binding it to label (for example the account it
// belongs to), so a sealed value can't be moved to another record.
func (b *Box) Seal(label, plain string) string {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	out := b.aead.Seal(nonce, nonce, []byte(plain), []byte(label))
	return "v1:" + base64.RawURLEncoding.EncodeToString(out)
}

// Open decrypts a value made by Seal with the same label.
func (b *Box) Open(label, sealed string) (string, error) {
	rest, ok := strings.CutPrefix(sealed, "v1:")
	if !ok {
		return "", errors.New("secret: unknown format")
	}
	raw, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return "", err
	}
	n := b.aead.NonceSize()
	if len(raw) < n {
		return "", errors.New("secret: too short")
	}
	plain, err := b.aead.Open(nil, raw[:n], raw[n:], []byte(label))
	if err != nil {
		return "", errors.New("secret: wrong key or tampered value")
	}
	return string(plain), nil
}

// Derive returns a 32-byte key for purpose (HMAC-SHA256 of the box key).
func (b *Box) Derive(purpose string) []byte {
	m := hmac.New(sha256.New, b.key)
	m.Write([]byte("hcp-matrix-v1\n" + purpose))
	return m.Sum(nil)
}
