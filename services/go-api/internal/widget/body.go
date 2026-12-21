package widget

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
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

// fieldError is one entry of details.fields. The reason is a fixed text, and path never holds
// a name that the client chose.
type fieldError struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// rootPath is the path of an error of the body as a whole.
const rootPath = "$"

func validationFailed(path, reason string) *apierror.Error {
	e := apierror.New(http.StatusUnprocessableEntity, apierror.CodeValidationFailed, false).
		With("fields", []fieldError{{Path: path, Reason: reason}})
	return &e
}

func messageTooLong() *apierror.Error {
	e := apierror.New(http.StatusRequestEntityTooLarge, apierror.CodeMessageTooLong, false).
		With("max_length", maxMessageLength)
	return &e
}

func invalidBody() *apierror.Error {
	e := apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).With("parameter", "body")
	return &e
}

// readBody reads at most limit bytes; a larger body is tooLarge.
func readBody(w http.ResponseWriter, r *http.Request, limit int64, tooLarge *apierror.Error) ([]byte, *apierror.Error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		return nil, tooLarge
	case err != nil:
		// The client stalled or left.
		return nil, invalidBody()
	}
	return body, nil
}

// decodeObject splits a JSON object into its fields. It reads into a map, because decoding into
// a struct would also accept a field name in another letter case and replace invalid UTF-8.
func decodeObject(body []byte, allowed ...string) (map[string]json.RawMessage, *apierror.Error) {
	if !utf8.Valid(body) || !json.Valid(body) {
		return nil, invalidBody()
	}
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		return nil, validationFailed(rootPath, "must be an object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, invalidBody()
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return nil, validationFailed(rootPath, "has an unknown field")
		}
	}
	return fields, nil
}

// decodeString reads a string field. ok is false for any other type, null included.
func decodeString(raw json.RawMessage) (s string, ok bool) {
	if !bytes.HasPrefix(raw, []byte(`"`)) {
		return "", false
	}
	return s, json.Unmarshal(raw, &s) == nil
}

// checkSessionBody validates CreateSessionRequest: an empty body, or an object with an optional
// human_check_token. The token is ignored: the human check is not enabled.
func checkSessionBody(body []byte) *apierror.Error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	const field = "human_check_token"
	fields, apiErr := decodeObject(body, field)
	if apiErr != nil {
		return apiErr
	}
	raw, given := fields[field]
	if !given {
		return nil
	}
	token, ok := decodeString(raw)
	if n := utf8.RuneCountInString(token); !ok || n < 1 || n > maxHumanToken {
		return validationFailed(field, "must be a string of 1 to 4096 characters")
	}
	return nil
}

// parseMessage reads SendMessageRequest. The message comes back as received, not trimmed.
func parseMessage(body []byte) (string, *apierror.Error) {
	const field = "message"
	fields, apiErr := decodeObject(body, field)
	if apiErr != nil {
		return "", apiErr
	}
	raw, given := fields[field]
	if !given {
		return "", validationFailed(field, "is required")
	}
	message, ok := decodeString(raw)
	switch {
	case !ok:
		return "", validationFailed(field, "must be a string")
	case utf8.RuneCountInString(message) > maxMessageLength:
		return "", messageTooLong()
	case strings.TrimFunc(message, isBlank) == "":
		return "", validationFailed(field, "must not be blank")
	case strings.ContainsRune(message, 0):
		// PostgreSQL text cannot hold it.
		return "", validationFailed(field, "must not contain a NUL character")
	}
	return message, nil
}

// isBlank is the whitespace of ai-service (Python's str.strip), which refuses a blank message
// too: Unicode white space and the separators U+001C to U+001F.
func isBlank(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}
