package health

import (
	"net/http"
	"regexp"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	livePath = "/internal/health/live"
	// requestIDHeader and requestIDAttribute follow gateway.yaml and ADR-011.
	requestIDHeader    = "X-Request-ID"
	requestIDAttribute = "request_id"
)

// requestIDPattern is the RequestId schema of gateway.yaml: a UUID or a ULID.
var requestIDPattern = regexp.MustCompile(
	`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25})$`)

// Traced wraps the internal listener's handler in OpenTelemetry server spans. The
// listener is internal, so the span joins the caller's trace.
//
// A probe is traced only when the request carries traceparent, and /live never:
// Compose polls the probes every few seconds without one, and those traces would bury
// the real ones. ai-service sends traceparent on its readiness call, so that call shows
// up in the caller's trace.
//
// Until Stage 2 adds request-ID middleware, the request_id span attribute is set here
// (ADR-011: every span has one). A valid incoming X-Request-ID is kept; a missing or
// invalid one is replaced by a new UUIDv7, as go-api creates them. The probes' response
// contract has no X-Request-ID header, so the ID goes to the span only.
func Traced(h http.Handler) http.Handler {
	withID := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if span := trace.SpanFromContext(r.Context()); span.IsRecording() {
			id := r.Header.Get(requestIDHeader)
			if !requestIDPattern.MatchString(id) {
				id = newRequestID()
			}
			span.SetAttributes(attribute.String(requestIDAttribute, id))
		}
		h.ServeHTTP(w, r)
	})
	return otelhttp.NewHandler(withID, "gateway-internal",
		otelhttp.WithFilter(func(r *http.Request) bool {
			return r.URL.Path != livePath && r.Header.Get("traceparent") != ""
		}),
	)
}

// newRequestID returns a new UUIDv7. NewV7 fails only when crypto/rand fails, and since
// Go 1.24 crypto/rand crashes the program instead, so Must never panics in practice.
func newRequestID() string {
	return uuid.Must(uuid.NewV7()).String()
}
