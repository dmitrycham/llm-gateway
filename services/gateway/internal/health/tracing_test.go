package health_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/health"
)

const (
	callerTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerTraceparent = "00-" + callerTraceID + "-00f067aa0ba902b7-01"
	callerRequestID   = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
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

func tracedProbe() http.Handler {
	return health.Traced(health.Handler(func(context.Context) bool { return true }, time.Second, func() bool { return false }))
}

func serve(t *testing.T, h http.Handler, path string, headers map[string]string) int {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func attr(span sdktrace.ReadOnlySpan, key string) (string, bool) {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.AsString(), true
		}
	}
	return "", false
}

func TestTracedReadyJoinsCallerTrace(t *testing.T) {
	spans := recordSpans(t)
	code := serve(t, tracedProbe(), "/internal/health/ready", map[string]string{
		"traceparent": callerTraceparent, "X-Request-ID": callerRequestID,
	})
	if code != http.StatusOK {
		t.Errorf("status = %d, want 200", code)
	}
	ended := spans.Ended()
	if len(ended) != 1 {
		t.Fatalf("got %d spans, want 1", len(ended))
	}
	if got := ended[0].SpanContext().TraceID().String(); got != callerTraceID {
		t.Errorf("trace ID = %s, want the caller's %s", got, callerTraceID)
	}
	if got, _ := attr(ended[0], "request_id"); got != callerRequestID {
		t.Errorf("request_id = %q, want %q", got, callerRequestID)
	}
}

func TestTracedGeneratesMissingOrInvalidRequestID(t *testing.T) {
	cases := map[string]map[string]string{
		"missing": {"traceparent": callerTraceparent},
		"invalid": {"traceparent": callerTraceparent, "X-Request-ID": "nginx-abc"},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			spans := recordSpans(t)
			serve(t, tracedProbe(), "/internal/health/ready", headers)
			ended := spans.Ended()
			if len(ended) != 1 {
				t.Fatalf("got %d spans, want 1", len(ended))
			}
			got, _ := attr(ended[0], "request_id")
			parsed, err := uuid.Parse(got)
			if err != nil || parsed.Version() != 7 {
				t.Errorf("request_id = %q, want a generated UUIDv7", got)
			}
		})
	}
}

func TestTracedSkipsUntracedProbes(t *testing.T) {
	cases := map[string]struct {
		path    string
		headers map[string]string
	}{
		"ready without traceparent": {path: "/internal/health/ready"},
		"live without traceparent":  {path: "/internal/health/live"},
		"live with traceparent": {
			path: "/internal/health/live", headers: map[string]string{"traceparent": callerTraceparent},
		},
		"metrics without traceparent": {path: "/metrics"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spans := recordSpans(t)
			h := health.Traced(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					w.WriteHeader(http.StatusOK)
					return
				}
				health.Handler(func(context.Context) bool { return true }, time.Second, func() bool { return false }).ServeHTTP(w, r)
			}))
			if code := serve(t, h, tc.path, tc.headers); code != http.StatusOK {
				t.Errorf("status = %d, want 200", code)
			}
			if n := len(spans.Ended()); n != 0 {
				t.Errorf("got %d spans, want 0", n)
			}
		})
	}
}

func TestTracedInternalV1AlwaysTraced(t *testing.T) {
	cases := map[string]struct {
		headers         map[string]string
		wantTraceID     string
		wantRequestID   string
		wantGeneratedID bool
	}{
		"without traceparent starts new trace": {
			headers:       map[string]string{"X-Request-ID": callerRequestID},
			wantRequestID: callerRequestID,
		},
		"without traceparent or request id generates UUIDv7": {
			wantGeneratedID: true,
		},
		"with traceparent joins caller trace": {
			headers:       map[string]string{"traceparent": callerTraceparent, "X-Request-ID": callerRequestID},
			wantTraceID:   callerTraceID,
			wantRequestID: callerRequestID,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spans := recordSpans(t)
			h := health.Traced(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/v1/embeddings", http.NoBody)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			ended := spans.Ended()
			if len(ended) != 1 {
				t.Fatalf("got %d spans, want 1", len(ended))
			}
			if tc.wantTraceID != "" {
				if got := ended[0].SpanContext().TraceID().String(); got != tc.wantTraceID {
					t.Errorf("trace ID = %s, want %s", got, tc.wantTraceID)
				}
			} else if !ended[0].SpanContext().TraceID().IsValid() {
				t.Error("expected a valid new trace ID")
			}
			gotID, ok := attr(ended[0], "request_id")
			if !ok {
				t.Fatal("span lacks request_id attribute")
			}
			if tc.wantRequestID != "" && gotID != tc.wantRequestID {
				t.Errorf("request_id = %q, want %q", gotID, tc.wantRequestID)
			}
			if tc.wantGeneratedID {
				parsed, err := uuid.Parse(gotID)
				if err != nil || parsed.Version() != 7 {
					t.Errorf("request_id = %q, want a generated UUIDv7", gotID)
				}
			}
		})
	}
}
