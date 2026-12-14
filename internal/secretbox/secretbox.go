// Package secretbox encrypts signing secrets before they reach the database.
// They cannot be hashed like passwords, because HMAC needs the original key.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"fmt"
)

type Box struct{ aead cipher.AEAD }

// New takes a 32 byte key and returns an AES-256-GCM box. Each Seal call uses a
// fresh random nonce, stored in front of the ciphertext.
func New(key []byte) (Box, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return Box{}, fmt.Errorf("encryption key: %w", err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return Box{}, fmt.Errorf("encryption key: %w", err)
	}
	return Box{aead}, nil
}

func (b Box) Seal(secret string) []byte {
	return b.aead.Seal(nil, nil, []byte(secret), nil)
}

func (b Box) Open(sealed []byte) (string, error) {
	plain, err := b.aead.Open(nil, nil, sealed, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt signing secret (was ENCRYPTION_KEY changed?): %w", err)
	}
	return string(plain), nil
}
