package telemetry_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/telemetry"
)

var discard = slog.New(slog.DiscardHandler)

func env(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// sampledParent returns a context with a remote, sampled parent span, as the
// TraceContext propagator would extract it from an incoming traceparent.
func sampledParent(t *testing.T) (context.Context, trace.SpanContext) {
	t.Helper()
	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatal(err)
	}
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatal(err)
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	return trace.ContextWithRemoteSpanContext(t.Context(), sc), sc
}

func shutdown(t *testing.T, s telemetry.Shutdown) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Second)
	defer cancel()
	if err := s(ctx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

func TestNoEndpointRecordsNothingButKeepsTraceIDs(t *testing.T) {
	tp, stop, err := telemetry.NewProvider(t.Context(), env(nil), "gateway", discard)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(t, stop)
	tracer := tp.Tracer("test")

	_, root := tracer.Start(t.Context(), "root")
	defer root.End()
	if root.IsRecording() {
		t.Error("root span is recording without an endpoint")
	}
	if !root.SpanContext().IsValid() {
		t.Error("root span has no valid trace ID; logs need one")
	}

	// A sampled incoming parent must not turn recording on.
	ctx, parent := sampledParent(t)
	_, child := tracer.Start(ctx, "child")
	defer child.End()
	if child.IsRecording() {
		t.Error("child of a sampled parent is recording without an endpoint")
	}
	if got := child.SpanContext().TraceID(); got != parent.TraceID() {
		t.Errorf("trace ID = %s, want the parent's %s", got, parent.TraceID())
	}
}

func TestEndpointRecords(t *testing.T) {
	// The exporter reads the process environment; nothing listens there and nothing is
	// exported, because the span is never ended.
	t.Setenv(telemetry.EnvEndpoint, "http://127.0.0.1:1")
	tp, stop, err := telemetry.NewProvider(t.Context(), env(map[string]string{
		telemetry.EnvEndpoint: "http://127.0.0.1:1",
	}), "gateway", discard)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(t, stop)

	ctx, parent := sampledParent(t)
	_, span := tp.Tracer("test").Start(ctx, "child")
	if !span.IsRecording() {
		t.Error("span is not recording with an endpoint set")
	}
	if got := span.SpanContext().TraceID(); got != parent.TraceID() {
		t.Errorf("trace ID = %s, want the parent's %s", got, parent.TraceID())
	}
}

func TestSDKDisabledWinsOverEndpoint(t *testing.T) {
	for _, value := range []string{"true", "TRUE", " True "} {
		t.Run(value, func(t *testing.T) {
			tp, stop, err := telemetry.NewProvider(t.Context(), env(map[string]string{
				telemetry.EnvSDKDisabled: value,
				telemetry.EnvEndpoint:    "http://127.0.0.1:1",
			}), "gateway", discard)
			if err != nil {
				t.Fatal(err)
			}
			defer shutdown(t, stop)
			if _, ok := tp.(noop.TracerProvider); !ok {
				t.Errorf("provider = %T, want noop.TracerProvider", tp)
			}
		})
	}
}

func TestSetupPropagatesTraceContextWhenDisabled(t *testing.T) {
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	stop, err := telemetry.Setup(t.Context(), env(map[string]string{
		telemetry.EnvSDKDisabled: "true",
		telemetry.EnvEndpoint:    "http://127.0.0.1:1",
	}), "gateway", discard)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(t, stop)

	// The no-op tracer keeps the incoming span context, so the next hop joins the trace.
	ctx, parent := sampledParent(t)
	member, err := baggage.NewMember("user", "secret")
	if err != nil {
		t.Fatal(err)
	}
	bag, err := baggage.New(member)
	if err != nil {
		t.Fatal(err)
	}
	ctx = baggage.ContextWithBaggage(ctx, bag)
	ctx, span := otel.Tracer("test").Start(ctx, "child")
	defer span.End()
	header := http.Header{}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(header))
	want := "00-" + parent.TraceID().String() + "-" + parent.SpanID().String() + "-01"
	if got := header.Get("traceparent"); got != want {
		t.Errorf("traceparent = %q, want %q", got, want)
	}
	if got := header.Get("baggage"); got != "" {
		t.Errorf("baggage = %q, want none", got)
	}
}

func TestExportErrorsDoNotLogTheEndpoint(t *testing.T) {
	prevTP, prevProp, prevErr := otel.GetTracerProvider(), otel.GetTextMapPropagator(), otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		otel.SetErrorHandler(prevErr)
	})
	var buf bytes.Buffer
	stop, err := telemetry.Setup(t.Context(), env(nil), "gateway", slog.New(slog.NewJSONHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(t, stop)

	// The format of otlptracehttp's error for a non-retryable response (client.go).
	const marker = "s3cr3t-token"
	otel.Handle(errors.New("failed to send to https://user:pw@collector:4318/" + marker +
		"/v1/traces?key=" + marker + ": 401 Unauthorized (body: denied)"))
	otel.Handle(errors.New("retry with url: /" + marker + "/v1/traces (connection refused)"))

	out := buf.String()
	if strings.Contains(out, marker) || strings.Contains(out, "user:pw") {
		t.Errorf("log leaks the endpoint: %s", out)
	}
	for _, want := range []string{"opentelemetry error", "[redacted-url]", "401 Unauthorized", "connection refused"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q: %s", want, out)
		}
	}
}
