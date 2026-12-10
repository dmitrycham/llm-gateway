package health

import (
	"net/http"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
)

const (
	livePath    = "/internal/health/live"
	internalV1P = "/internal/v1/"
)

// Traced wraps the internal listener's handler in OpenTelemetry server spans. The
// listener is internal, so the span joins the caller's trace.
//
// /internal/v1/* requests are always traced (joining traceparent when present, starting a
// new trace otherwise). A probe or /metrics scrape is traced only when the request
// carries traceparent, and /live never: Compose polls the probes every few seconds
// without one, and those traces would bury the real ones. ai-service sends traceparent on
// its readiness call, so that call shows up in the caller's trace.
//
// The probes do not run requestid.Middleware, so the request_id span attribute is set
// here (ADR-011: every span has one). A valid incoming X-Request-ID is kept; a missing or
// invalid one is replaced by a new UUIDv7, as go-api creates them. The probes' response
// contract has no X-Request-ID header, so the ID goes to the span only.
func Traced(h http.Handler) http.Handler {
	withID := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if span := trace.SpanFromContext(r.Context()); span.IsRecording() {
			id := r.Header.Get(requestid.Header)
			if !requestid.Valid(id) {
				id = requestid.New()
			}
			span.SetAttributes(attribute.String(requestid.SpanAttribute, id))
		}
		h.ServeHTTP(w, r)
	})
	return otelhttp.NewHandler(withID, "gateway-internal",
		otelhttp.WithFilter(func(r *http.Request) bool {
			if strings.HasPrefix(r.URL.Path, internalV1P) {
				return true
			}
			return r.URL.Path != livePath && r.Header.Get("traceparent") != ""
		}),
	)
}
