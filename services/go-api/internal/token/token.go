// Package token makes the random session tokens of guests and administrators, and the hashes
// that the database keeps of them.
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// tokenBytes is the size of a session token before encoding: 256 bits (FR-01).
const tokenBytes = 32

// New returns a random session token: 43 characters of base64url without padding.
func New() string {
	b := make([]byte, tokenBytes)
	_, _ = rand.Read(b) // never fails: since Go 1.24 crypto/rand crashes the program instead
	return base64.RawURLEncoding.EncodeToString(b)
}

// Hash is what the database keeps of a token. A plain SHA-256 is enough: the token is
// random, so there is nothing to guess.
func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
