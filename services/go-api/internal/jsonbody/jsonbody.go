// Package jsonbody reads and checks the JSON bodies of the public API. Its errors never hold a
// value or a name that the client sent.
package jsonbody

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

// FieldError is one entry of details.fields. The reason is a fixed text, and path never holds
// a name that the client chose.
type FieldError struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// RootPath is the path of an error of the body as a whole.
const RootPath = "$"

// ValidationFailed is the 422 of one field.
func ValidationFailed(path, reason string) *apierror.Error {
	e := apierror.New(http.StatusUnprocessableEntity, apierror.CodeValidationFailed, false).
		With("fields", []FieldError{{Path: path, Reason: reason}})
	return &e
}

// Invalid is the 400 of a body that is not readable JSON.
func Invalid() *apierror.Error {
	e := apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).With("parameter", "body")
	return &e
}

// Read reads at most limit bytes; a larger body is tooLarge.
func Read(w http.ResponseWriter, r *http.Request, limit int64, tooLarge *apierror.Error) ([]byte, *apierror.Error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		return nil, tooLarge
	case err != nil:
		// The client stalled or left.
		return nil, Invalid()
	}
	return body, nil
}

// DecodeObject splits a JSON object into its fields. It reads into a map, because decoding into
// a struct would also accept a field name in another letter case and replace invalid UTF-8.
func DecodeObject(body []byte, allowed ...string) (map[string]json.RawMessage, *apierror.Error) {
	if !utf8.Valid(body) || !json.Valid(body) {
		return nil, Invalid()
	}
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		return nil, ValidationFailed(RootPath, "must be an object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, Invalid()
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return nil, ValidationFailed(RootPath, "has an unknown field")
		}
	}
	return fields, nil
}

// DecodeString reads a string field. ok is false for any other type, null included.
func DecodeString(raw json.RawMessage) (s string, ok bool) {
	if !bytes.HasPrefix(raw, []byte(`"`)) {
		return "", false
	}
	return s, json.Unmarshal(raw, &s) == nil
}

// IsBlank reports whether s has nothing but the whitespace of ai-service (Python's str.strip),
// which refuses a blank text too: Unicode white space and the separators U+001C to U+001F.
func IsBlank(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return !unicode.IsSpace(r) && (r < 0x1c || r > 0x1f)
	})
}
