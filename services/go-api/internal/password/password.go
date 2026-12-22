// Package password generates, hashes and checks the passwords of administrators.
//
// The hash is PBKDF2-HMAC-SHA256 of the standard library. The stored text names the algorithm and
// the iterations, so a later change of either keeps the old hashes valid. No error holds a
// password or a stored hash.
package password

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const (
	algorithm = "pbkdf2-sha256"
	// iterations is the minimum of OWASP for PBKDF2-HMAC-SHA256: about 50 ms per check.
	iterations = 600_000
	// maxIterations bounds a stored value, so a broken row cannot block a CPU.
	maxIterations = 10_000_000
	saltBytes     = 16
	keyBytes      = 32
	// generatedBytes is the size of a generated password before encoding: 192 bits.
	generatedBytes = 24
)

var errMalformed = errors.New("password: malformed hash")

// Dummy returns a valid hash of a random password, always the same one. A login without a usable
// user checks against it, so it takes as long as one with a wrong password.
var Dummy = sync.OnceValues(func() (string, error) { return Hash(Generate()) })

// Generate returns a random password: 32 characters of base64url.
func Generate() string {
	return base64.RawURLEncoding.EncodeToString(random(generatedBytes))
}

// Hash returns the text to store: pbkdf2-sha256$<iterations>$<salt>$<key>, the last two in base64
// without padding.
func Hash(password string) (string, error) {
	salt := random(saltBytes)
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, keyBytes)
	if err != nil {
		return "", fmt.Errorf("password: hash: %w", err)
	}
	return strings.Join([]string{
		algorithm,
		strconv.Itoa(iterations),
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	}, "$"), nil
}

// Verify reports whether encoded is a hash of the password. The error means that encoded is not a
// valid hash.
func Verify(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != algorithm {
		return false, errMalformed
	}
	// The errors of the parsers are not wrapped: they quote the text.
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > maxIterations {
		return false, errMalformed
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false, errMalformed
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(want) != keyBytes {
		return false, errMalformed
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, keyBytes)
	if err != nil {
		return false, fmt.Errorf("password: verify: %w", err)
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails: since Go 1.24 crypto/rand crashes the program instead
	return b
}
