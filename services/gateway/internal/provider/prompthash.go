package provider

import (
	"crypto/sha256"
	"encoding/json"
)

// hashedMessage fixes the form that PromptHash hashes. Message has no JSON tags, so
// renaming one of its fields would otherwise change every hash.
type hashedMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

// PromptHash returns the SHA-256 of the messages as sent to the provider (LGW-31), for the
// audit event. Call it after the PII policy, so on a cloud model with redaction the hash
// covers the placeholders, never the values they replaced.
func PromptHash(msgs []Message) []byte {
	hm := make([]hashedMessage, len(msgs))
	for i, m := range msgs {
		hm[i] = hashedMessage(m)
	}
	// Strings and a slice of a fixed struct always marshal.
	b, _ := json.Marshal(hm) //nolint:errchkjson // see above
	sum := sha256.Sum256(b)
	return sum[:]
}
