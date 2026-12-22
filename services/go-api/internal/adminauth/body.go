package adminauth

import (
	"encoding/json"
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// Limits of LoginRequest.
const (
	// maxLoginBody leaves room for a client that escapes every code point: a surrogate pair takes
	// 12 bytes, so maxPasswordLength code points need about 12 KB.
	maxLoginBody = 16 << 10
	// maxPasswordLength is in Unicode code points.
	maxPasswordLength = 1024
	minEmailLength    = 3
	maxEmailLength    = 254
)

type credentials struct {
	// email is in lowercase.
	email    string
	password string
}

// readCredentials reads LoginRequest. Its errors never quote a value.
func readCredentials(w http.ResponseWriter, r *http.Request) (credentials, *apierror.Error) {
	const emailField, passwordField = "email", "password"
	body, apiErr := jsonbody.Read(w, r, maxLoginBody,
		jsonbody.ValidationFailed(jsonbody.RootPath, "must have at most 16384 bytes"))
	if apiErr != nil {
		return credentials{}, apiErr
	}
	fields, apiErr := jsonbody.DecodeObject(body, emailField, passwordField)
	if apiErr != nil {
		return credentials{}, apiErr
	}
	given, apiErr := stringField(fields, emailField)
	if apiErr != nil {
		return credentials{}, apiErr
	}
	email, ok := NormalizeEmail(given)
	if !ok {
		return credentials{}, jsonbody.ValidationFailed(emailField, "must be an email address of 3 to 254 ASCII characters")
	}
	password, apiErr := stringField(fields, passwordField)
	if apiErr != nil {
		return credentials{}, apiErr
	}
	if n := utf8.RuneCountInString(password); n < 1 || n > maxPasswordLength {
		return credentials{}, jsonbody.ValidationFailed(passwordField, "must have 1 to 1024 characters")
	}
	return credentials{email: email, password: password}, nil
}

func stringField(fields map[string]json.RawMessage, name string) (string, *apierror.Error) {
	raw, given := fields[name]
	if !given {
		return "", jsonbody.ValidationFailed(name, "is required")
	}
	value, ok := jsonbody.DecodeString(raw)
	if !ok {
		return "", jsonbody.ValidationFailed(name, "must be a string")
	}
	return value, nil
}

// NormalizeEmail returns the email in lowercase, the form of app.users. ok is false when it is not
// a bare address of 3 to 254 printable ASCII characters. Nothing is trimmed.
func NormalizeEmail(email string) (normalized string, ok bool) {
	if len(email) < minEmailLength || len(email) > maxEmailLength ||
		strings.ContainsFunc(email, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", false
	}
	// ParseAddress also accepts a display name, a comment and angle brackets; all of them change
	// Address.
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return "", false
	}
	return strings.ToLower(email), true
}

// The bodies of public.yaml.

type sessionBody struct {
	CSRFToken  string           `json:"csrf_token"`
	ExpiresAt  time.Time        `json:"expires_at"`
	User       userBody         `json:"user"`
	Workspaces []membershipBody `json:"workspaces"`
}

type userBody struct {
	UserID uuid.UUID `json:"user_id"`
	Email  string    `json:"email"`
}

type membershipBody struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	Name        string    `json:"name"`
	Role        string    `json:"role"`
}

func newSessionBody(session store.AdminSession, csrf string) sessionBody {
	// Never nil: the contract requires the list.
	workspaces := make([]membershipBody, len(session.Memberships))
	for i, m := range session.Memberships {
		workspaces[i] = membershipBody{WorkspaceID: m.WorkspaceID, Name: m.Name, Role: m.Role}
	}
	return sessionBody{
		CSRFToken:  csrf,
		ExpiresAt:  session.ExpiresAt.UTC(),
		User:       userBody{UserID: session.UserID, Email: session.Email},
		Workspaces: workspaces,
	}
}
