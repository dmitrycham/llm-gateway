// Package apikey creates and hashes application API keys.
//
// A key is "lgw_" plus 32 random bytes in unpadded base64url. Only its SHA-256 is stored
// (spec §8.1). A slow password hash such as bcrypt is not needed: the key has 256 random
// bits, so it cannot be guessed, and the lookup needs a deterministic hash to find the row
// by an index.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// Prefix starts every key, so a leaked key is easy to recognize (for example by secret
// scanners).
const Prefix = "lgw_"

// DisplayLen is the length of the non-secret key prefix stored for operators: "lgw_" and
// 8 characters (48 random bits).
const DisplayLen = len(Prefix) + 8

const randomBytes = 32

// Generate returns a new key, its display prefix and its hash.
func Generate() (key, displayPrefix string, hash []byte) {
	b := make([]byte, randomBytes)
	// Since Go 1.24 crypto/rand.Read never returns an error: it crashes the program instead.
	_, _ = rand.Read(b)
	key = Prefix + base64.RawURLEncoding.EncodeToString(b)
	return key, key[:DisplayLen], Hash(key)
}

// Hash returns the SHA-256 of key, the value stored in gateway.api_keys.key_hash.
func Hash(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}
