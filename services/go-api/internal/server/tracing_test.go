package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/health"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
)

const (
	clientTraceID    = "4bf92f3577b34da6a3ce929d0e0e4736"
	clientTraceparen = "00-" + clientTraceID + "-00f067aa0ba902b7-01"
)

// recordSpans installs a recording global tracer provider for one test. otelhttp reads
// the global provider and propagator, as in production.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return rec
}

func TestHandlerLinksClientTraceInsteadOfJoining(t *testing.T) {
	spans := recordSpans(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nope", http.NoBody)
	req.Header.Set("traceparent", clientTraceparen)
	rec := httptest.NewRecorder()
	server.NewHandler(discard, metrics.New()).ServeHTTP(rec, req)

	ended := spans.Ended()
	if len(ended) != 1 {
		t.Fatalf("got %d spans, want 1", len(ended))
	}
	span := ended[0]
	if got := span.SpanContext().TraceID().String(); got == clientTraceID {
		t.Error("server span joined the client's trace")
	}
	if span.Parent().IsValid() {
		t.Errorf("server span has a parent %v, want a new root", span.Parent())
	}
	links := span.Links()
	if len(links) != 1 || links[0].SpanContext.TraceID().String() != clientTraceID {
		t.Errorf("links = %v, want one link to the client's trace", links)
	}
	var gotID string
	for _, kv := range span.Attributes() {
		if string(kv.Key) == requestid.SpanAttribute {
			gotID = kv.Value.AsString()
		}
	}
	if want := rec.Header().Get(requestid.Header); gotID == "" || gotID != want {
		t.Errorf("%s = %q, want the response X-Request-ID %q", requestid.SpanAttribute, gotID, want)
	}
}

func TestHandlerDoesNotTraceHealth(t *testing.T) {
	cases := []struct {
		path string
		code int
	}{
		{"/health/live", http.StatusOK},
		// No dependency is configured.
		{"/health/ready", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			spans := recordSpans(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, http.NoBody)
			req.Header.Set("traceparent", clientTraceparen)
			rec := httptest.NewRecorder()
			server.NewHandler(discard, metrics.New(), health.Routes(nil, nil)).ServeHTTP(rec, req)

			if rec.Code != tc.code {
				t.Errorf("status = %d, want %d", rec.Code, tc.code)
			}
			if n := len(spans.Ended()); n != 0 {
				t.Errorf("got %d spans for %s, want 0", n, tc.path)
			}
		})
	}
}
