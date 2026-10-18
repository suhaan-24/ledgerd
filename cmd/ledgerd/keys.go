package main

import (
	"crypto/hmac"
	"crypto/sha256"
)

// deriveKey derives a purpose-specific key from the master secret, so the
// JWT signing key and the cursor-signing key are never the same bytes.
func deriveKey(secret []byte, purpose string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("ledgerd/" + purpose))
	return m.Sum(nil)
}
