// Package telemetry sets up OpenTelemetry tracing (ADR-011).
//
// The same package exists in services/gateway: the Go services are separate modules
// without a shared module yet, so a change here must be copied there.
package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Standard OpenTelemetry variables (SDK environment variable specification).
const (
	EnvSDKDisabled    = "OTEL_SDK_DISABLED"
	EnvServiceName    = "OTEL_SERVICE_NAME"
	EnvEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	EnvTracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
)

// urlPattern matches a URL in error text, up to whitespace or a quote; urlFieldPattern
// matches the value of a "url:" or "url=" field, which some clients print as a bare path.
var (
	urlPattern      = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"']+`)
	urlFieldPattern = regexp.MustCompile(`(?i)\b(url[:=]\s*)[^\s"')]+`)
)

// redactURLs replaces every URL in s. Exporter errors contain the request URL ("failed
// to send to <url>: 401 Unauthorized"), and an operator-supplied endpoint can carry
// credentials or a token in its path or query. The rest of the message (status, cause)
// stays, because that is what an operator needs to fix the export.
func redactURLs(s string) string {
	s = urlPattern.ReplaceAllString(s, "[redacted-url]")
	return urlFieldPattern.ReplaceAllString(s, "${1}[redacted-url]")
}

// Shutdown flushes buffered spans and stops the tracer provider.
type Shutdown func(ctx context.Context) error

// Setup installs the global tracer provider and the W3C TraceContext propagator and
// returns the provider's Shutdown. Baggage is not propagated: it could carry user data
// from one service to the next.
//
// The propagator is installed in every mode, so an incoming traceparent always reaches
// the next hop. See NewProvider for the modes.
func Setup(ctx context.Context, getenv func(string) string, serviceName string, logger *slog.Logger) (Shutdown, error) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	// Export failures must show up as JSON log lines, not as plain text on stderr, and
	// without the endpoint URL.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		logger.Warn("opentelemetry error", "error", redactURLs(err.Error()))
	}))
	tp, shutdown, err := NewProvider(ctx, getenv, serviceName, logger)
	if err != nil {
		return nil, err
	}
	otel.SetTracerProvider(tp)
	return shutdown, nil
}

// NewProvider returns the tracer provider for the environment:
//
//   - OTEL_SDK_DISABLED=true: a no-op provider, even with an endpoint set. The Go SDK
//     does not read this variable itself.
//   - no OTLP endpoint (the base Compose stack): an SDK provider that records nothing
//     (AlwaysOff, not ParentBased, so a sampled incoming parent cannot turn recording
//     on). Spans still get valid trace IDs for logs and outgoing traceparent headers.
//   - an OTLP endpoint (the observability profile): spans are recorded and exported over
//     OTLP/HTTP in batches. An unreachable collector only produces logged export errors;
//     it never fails start-up or a request.
func NewProvider(ctx context.Context, getenv func(string) string, serviceName string, logger *slog.Logger) (trace.TracerProvider, Shutdown, error) {
	if strings.EqualFold(strings.TrimSpace(getenv(EnvSDKDisabled)), "true") {
		logger.Info("tracing disabled", "reason", EnvSDKDisabled)
		return noop.NewTracerProvider(), func(context.Context) error { return nil }, nil
	}

	if name := strings.TrimSpace(getenv(EnvServiceName)); name != "" {
		serviceName = name
	}
	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attribute.String("service.name", serviceName)),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("resource: %w", err)
	}

	endpoint := strings.TrimSpace(getenv(EnvTracesEndpoint))
	if endpoint == "" {
		endpoint = strings.TrimSpace(getenv(EnvEndpoint))
	}
	if endpoint == "" {
		logger.Info("trace export off", "reason", EnvEndpoint+" is not set")
		tp := sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithSampler(sdktrace.NeverSample()),
		)
		return tp, tp.Shutdown, nil
	}

	// The exporter reads the OTEL_EXPORTER_OTLP_* variables itself, so the base and the
	// traces-specific endpoint keep their standard meaning. It connects lazily.
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("otlp exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
		sdktrace.WithBatcher(exp),
	)
	// The endpoint itself is not logged: an operator-supplied URL can carry credentials.
	logger.Info("trace export on")
	return tp, tp.Shutdown, nil
}
