// Package requestid gives every request of the gateway listeners an X-Request-ID.
//
// Unlike go-api, the gateway keeps a valid incoming ID: its callers (go-api, Python, the
// worker) already created one, and the ID must stay the same across hops (ADR-003). OpenAI
// clients may send their own; proxies such as ingress-nginx send IDs in other formats, so
// an invalid value is replaced, never rejected (gateway.yaml, XRequestIdOptional).
package requestid

import (
	"context"
	"net/http"
	"regexp"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Header is the request and response header that carries the request ID.
const Header = "X-Request-ID"

// SpanAttribute is the span attribute that holds the request ID (ADR-011).
const SpanAttribute = "request_id"

// Pattern is the RequestId schema of gateway.yaml: a UUID or a ULID.
var Pattern = regexp.MustCompile(
	`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25})$`)

type ctxKey struct{}

// New returns a new UUIDv7, as go-api creates them. NewV7 fails only when crypto/rand
// fails, and since Go 1.24 crypto/rand crashes the program instead, so Must never panics
// in practice.
func New() string {
	return uuid.Must(uuid.NewV7()).String()
}

// Valid reports whether id is a UUID or a ULID.
func Valid(id string) bool {
	return Pattern.MatchString(id)
}

// NewContext returns a copy of ctx that carries id.
func NewContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext returns the request ID stored in ctx, or "" if there is none.
func FromContext(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// Middleware keeps a valid incoming X-Request-ID and replaces a missing or invalid one
// with a new ID. The ID goes into the request context, the request header, the response
// header and the current span; the tracing middleware runs outside this one.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(Header)
		if !Valid(id) {
			id = New()
		}
		r.Header.Set(Header, id)
		w.Header().Set(Header, id)
		trace.SpanFromContext(r.Context()).SetAttributes(attribute.String(SpanAttribute, id))
		next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), id)))
	})
}
