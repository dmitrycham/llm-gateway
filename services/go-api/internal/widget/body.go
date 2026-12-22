package widget

import (
	"bytes"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
)

// Limits of the bodies.
const (
	maxSessionBody = 8 << 10
	// maxMessageBody leaves room for a client that escapes every code point: a surrogate pair
	// (\ud83d\ude00) takes 12 bytes, so maxMessageLength code points need about 24 KB.
	maxMessageBody = 32 << 10
	// maxMessageLength is in Unicode code points (spec §9.2).
	maxMessageLength = 2000
	maxHumanToken    = 4096
)

func messageTooLong() *apierror.Error {
	e := apierror.New(http.StatusRequestEntityTooLarge, apierror.CodeMessageTooLong, false).
		With("max_length", maxMessageLength)
	return &e
}

// checkSessionBody validates CreateSessionRequest: an empty body, or an object with an optional
// human_check_token. The token is ignored: the human check is not enabled.
func checkSessionBody(body []byte) *apierror.Error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	const field = "human_check_token"
	fields, apiErr := jsonbody.DecodeObject(body, field)
	if apiErr != nil {
		return apiErr
	}
	raw, given := fields[field]
	if !given {
		return nil
	}
	token, ok := jsonbody.DecodeString(raw)
	if n := utf8.RuneCountInString(token); !ok || n < 1 || n > maxHumanToken {
		return jsonbody.ValidationFailed(field, "must be a string of 1 to 4096 characters")
	}
	return nil
}

// parseMessage reads SendMessageRequest. The message comes back as received, not trimmed.
func parseMessage(body []byte) (string, *apierror.Error) {
	const field = "message"
	fields, apiErr := jsonbody.DecodeObject(body, field)
	if apiErr != nil {
		return "", apiErr
	}
	raw, given := fields[field]
	if !given {
		return "", jsonbody.ValidationFailed(field, "is required")
	}
	message, ok := jsonbody.DecodeString(raw)
	switch {
	case !ok:
		return "", jsonbody.ValidationFailed(field, "must be a string")
	case utf8.RuneCountInString(message) > maxMessageLength:
		return "", messageTooLong()
	case strings.TrimFunc(message, isBlank) == "":
		return "", jsonbody.ValidationFailed(field, "must not be blank")
	case strings.ContainsRune(message, 0):
		// PostgreSQL text cannot hold it.
		return "", jsonbody.ValidationFailed(field, "must not contain a NUL character")
	}
	return message, nil
}

// isBlank is the whitespace of ai-service (Python's str.strip), which refuses a blank message
// too: Unicode white space and the separators U+001C to U+001F.
func isBlank(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}
