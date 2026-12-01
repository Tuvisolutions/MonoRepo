// Package vault encrypts mailbox credentials at rest with AES-256-GCM.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

var ErrUnavailable = errors.New("credential encryption key is missing or invalid")

type Vault struct {
	aead cipher.AEAD
}

// New accepts the standard base64 encoding of exactly 32 random bytes.
func New(encodedKey string) (*Vault, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodedKey))
	if err != nil || len(key) != 32 {
		return nil, ErrUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}
	return &Vault{aead: aead}, nil
}

// Seal encrypts value as JSON. The associated data binds the ciphertext to a
// record identity so a ciphertext cannot be swapped onto another row.
func (v *Vault) Seal(associated string, value any) ([]byte, error) {
	plaintext, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode secret: %w", err)
	}
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	return append(nonce, v.aead.Seal(nil, nonce, plaintext, []byte(associated))...), nil
}

func (v *Vault) Open(associated string, sealed []byte, dest any) error {
	size := v.aead.NonceSize()
	if len(sealed) <= size {
		return errors.New("stored credentials are corrupt")
	}
	plaintext, err := v.aead.Open(nil, sealed[:size], sealed[size:], []byte(associated))
	if err != nil {
		return errors.New("stored credentials could not be decrypted (wrong key or tampered row)")
	}
	if err := json.Unmarshal(plaintext, dest); err != nil {
		return errors.New("stored credentials are corrupt")
	}
	return nil
}
