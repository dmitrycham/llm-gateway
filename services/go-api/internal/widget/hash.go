package widget

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// keyHash is sha256(session_id || key) of ADR-009. Both parts are UUIDs in lowercase, so they
// have a fixed length and need no separator, and the letter case of a key does not matter.
func keyHash(sessionID uuid.UUID, key string) []byte {
	sum := sha256.Sum256([]byte(sessionID.String() + strings.ToLower(key)))
	return sum[:]
}

// requestHash is the SHA-256 of the canonical JSON of the body: compact, without HTML
// escaping, the message as received.
func requestHash(message string) ([]byte, error) {
	var canonical bytes.Buffer
	enc := json.NewEncoder(&canonical)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Message string `json:"message"`
	}{message}); err != nil {
		return nil, fmt.Errorf("canonical body: %w", err)
	}
	// The encoder ends with a newline, which is not part of the canonical form.
	sum := sha256.Sum256(bytes.TrimSuffix(canonical.Bytes(), []byte("\n")))
	return sum[:], nil
}
