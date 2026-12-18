// Package anthropic is the chat adapter for the Claude API (provider name anthropic). It
// calls POST /v1/messages through the official Go SDK and maps the request and the
// response as in the ADR-013 field table; no SDK type leaves this package.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

const (
	name         = catalog.ProviderAnthropic
	dialTimeout  = 5 * time.Second
	maxErrorText = 200
	// noSDKTimeout is passed as the SDK's per-request timeout so that the request context's
	// deadline is the only bound. The SDK applies a per-request timeout only when it ends
	// before the context's deadline, which the gateway's deadline (GATEWAY_MAX_DEADLINE)
	// always does. Setting it also skips the SDK's own check that refuses a non-streaming
	// call with a large max_tokens ("streaming is required"): the gateway's deadline
	// already bounds the call.
	noSDKTimeout = 24 * time.Hour
	// statusOverloaded is Claude's 529 overloaded_error.
	statusOverloaded = 529
)

// Claude content block types the adapter knows. Thinking blocks are dropped: their
// tokens are counted in output_tokens, their text never reaches the client.
const (
	blockText             = "text"
	blockThinking         = "thinking"
	blockRedactedThinking = "redacted_thinking"
)

// Claude error types (the type field of an error response or an error event).
const (
	errTypeInvalidRequest = "invalid_request_error"
	errTypeAuthentication = "authentication_error"
	errTypeBilling        = "billing_error"
	errTypePermission     = "permission_error"
	errTypeNotFound       = "not_found_error"
	errTypeRequestTooBig  = "request_too_large"
	errTypeRateLimit      = "rate_limit_error"
	errTypeAPI            = "api_error"
	errTypeTimeout        = "timeout_error"
	errTypeOverloaded     = "overloaded_error"
)

// Adapter is the Claude API chat adapter.
type Adapter struct {
	client sdk.Client
	// apiKey is kept only to remove it from any provider text that ends up in an error
	// message. It is never logged or formatted.
	apiKey string
}

// New returns an adapter for the Claude API at baseURL (https://api.anthropic.com, or a
// compatible server such as a mock or Ollama's /v1/messages). A nil transport means a default one
// with a dial timeout. There is no overall client timeout: the request context's deadline
// bounds the whole call, a stream included.
//
// The SDK reads environment variables by default: ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN,
// ANTHROPIC_PROFILE and the federation variables (credentials), ANTHROPIC_BASE_URL,
// ANTHROPIC_CUSTOM_HEADERS and ANTHROPIC_WEBHOOK_SIGNING_KEY, and the
// ANTHROPIC_OPEN_TELEMETRY* variables of its own tracing. WithoutEnvironmentDefaults
// drops all of the first group (only the production base URL stays as the default, which
// WithBaseURL replaces), and WithoutOpenTelemetry turns the SDK's spans off, so neither
// their switch nor their content mode can put prompts into traces. The otelhttp
// transport makes the client span instead (ADR-011). So no environment variable can
// change the URL, add a header or add a credential (checked in SDK v2.21.0).
//
// The SDK sends the key as "Authorization: Bearer <key>", never in the URL or the body.
// The Claude API accepts a key in that header or in X-Api-Key (API migration guide
// 2026-10-21, "API keys are sent as Authorization: Bearer"); Ollama's /v1/messages accepts
// any key.
func New(baseURL, apiKey string, transport http.RoundTripper) *Adapter {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // stdlib default
		t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
		transport = t
	}
	client := sdk.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithoutOpenTelemetry(),
		option.WithAPIKey(apiKey),
		// baseURL comes from the operator's config (GATEWAY_ANTHROPIC_BASE_URL), never from a request.
		option.WithBaseURL(strings.TrimRight(baseURL, "/")),
		// Client spans make every provider call visible in the request's trace (ADR-011).
		option.WithHTTPClient(&http.Client{
			Transport: otelhttp.NewTransport(transport),
			// The Claude API never redirects. Go keeps the Authorization header on a
			// redirect to the same hostname, even from https to http, so following one
			// could send a real key in cleartext and get around the plaintextRealKey rule
			// of the config. The 3xx answer itself comes back, and refuseRedirect turns
			// it into a final provider_error.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}),
		option.WithMiddleware(refuseRedirect),
		// Retries belong to the gateway (LGW-57): one attempt per call.
		option.WithMaxRetries(0),
		// The request context's deadline bounds a stream; no idle limit of the SDK's own.
		option.WithStreamIdleTimeout(0),
	)
	return &Adapter{client: client, apiKey: apiKey}
}

// Generate implements provider.ChatProvider.
func (a *Adapter) Generate(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	start := time.Now()
	params, err := toParams(req)
	if err != nil {
		return provider.ChatResult{}, err
	}
	msg, err := a.client.Messages.New(ctx, params, option.WithRequestTimeout(noSDKTimeout))
	if err != nil {
		return provider.ChatResult{}, a.classify(ctx, err)
	}
	if msg == nil {
		// A 200 with the JSON body null decodes to a nil message and no error.
		return provider.ChatResult{}, malformed(errors.New("decode response: empty message"))
	}
	content, err := textOf(msg.Content)
	if err != nil {
		return provider.ChatResult{}, err
	}
	finish, err := mapStop(string(msg.StopReason))
	if err != nil {
		return provider.ChatResult{}, err
	}
	res := provider.ChatResult{
		Content:      content,
		Provider:     name,
		Model:        req.Model,
		Latency:      time.Since(start),
		FinishReason: finish,
		UsageSource:  provider.UsageUnknown,
	}
	if msg.JSON.Usage.Valid() {
		u := msg.Usage
		res.Usage = provider.Usage{
			InputTokens:      toInt(u.InputTokens),
			OutputTokens:     toInt(u.OutputTokens),
			CacheWriteTokens: toInt(u.CacheCreationInputTokens),
			CacheReadTokens:  toInt(u.CacheReadInputTokens),
		}
		res.UsageSource = provider.UsageFromProvider
	}
	return res, nil
}

// Stream implements provider.ChatProvider. It returns once message_start has arrived, so
// an HTTP error or a failed connection is returned here, before any content.
func (a *Adapter) Stream(ctx context.Context, req provider.ChatRequest) (provider.ChatStream, error) {
	start := time.Now()
	params, err := toParams(req)
	if err != nil {
		return nil, err
	}
	// Close cancels this context, which aborts a read that is blocked on the body.
	ctx, cancel := context.WithCancel(ctx)
	s := &stream{
		adapter: a, ctx: ctx, cancel: cancel, model: req.Model, start: start,
		events: a.client.Messages.NewStreaming(ctx, params),
	}
	if err := s.awaitStart(); err != nil {
		_ = s.Close() // the error is what matters; Close never fails
		return nil, err
	}
	return s, nil
}

// toParams maps the request as in the ADR-013 table. System and developer messages are
// joined into the top-level system prompt; sampling fields are never sent.
func toParams(req provider.ChatRequest) (sdk.MessageNewParams, error) {
	// The capability check (catalog: an anthropic entry declares only "stop") refuses such
	// requests before they get here; this guards against a bug, so nothing is dropped silently.
	if req.Temperature != nil || req.TopP != nil || req.PresencePenalty != nil || req.FrequencyPenalty != nil ||
		req.Seed != nil {
		return sdk.MessageNewParams{}, malformed(errors.New("request sets a sampling field the Claude API does not accept"))
	}
	maxTokens := req.DefaultMaxOutputTokens
	if req.MaxOutputTokens != nil {
		maxTokens = *req.MaxOutputTokens
	}
	if maxTokens < 1 {
		return sdk.MessageNewParams{}, malformed(errors.New(
			"no max_tokens: the request sets none and the catalog entry has no default_max_output_tokens"))
	}

	var (
		system []string
		msgs   []sdk.MessageParam
	)
	for _, m := range req.Messages {
		if m.Name != "" {
			return sdk.MessageNewParams{}, malformed(errors.New("request sets a message name the Claude API does not accept"))
		}
		switch m.Role {
		case provider.RoleSystem, provider.RoleDeveloper:
			system = append(system, m.Content)
		case provider.RoleUser:
			msgs = append(msgs, sdk.NewUserMessage(sdk.NewTextBlock(m.Content)))
		case provider.RoleAssistant:
			msgs = append(msgs, sdk.NewAssistantMessage(sdk.NewTextBlock(m.Content)))
		default:
			return sdk.MessageNewParams{}, malformed(fmt.Errorf("unknown message role %q", m.Role))
		}
	}

	p := sdk.MessageNewParams{
		Model:         req.Model,
		MaxTokens:     int64(maxTokens),
		Messages:      msgs,
		StopSequences: req.Stop,
	}
	if len(system) > 0 {
		p.System = []sdk.TextBlockParam{{Text: strings.Join(system, "\n\n")}}
	}
	if req.ReasoningEffort != "" {
		p.OutputConfig = sdk.OutputConfigParam{Effort: sdk.OutputConfigEffort(req.ReasoningEffort)}
	}
	return p, nil
}

// textOf joins the text blocks of a response. Thinking blocks are skipped; any other
// block (tool_use and the like) is a fault, because the gateway never asks for one.
func textOf(blocks []sdk.ContentBlockUnion) (string, error) {
	var b strings.Builder
	for _, c := range blocks {
		switch c.Type {
		case blockText:
			b.WriteString(c.Text)
		case blockThinking, blockRedactedThinking:
		default:
			return "", malformed(fmt.Errorf("unexpected content block %q", c.Type))
		}
	}
	return b.String(), nil
}

// mapStop maps a Claude stop reason to the OpenAI finish reason. tool_use, pause_turn and
// unknown reasons are faults: the gateway uses no tools, and a refusal fallback to another
// model is LGW-58's job.
func mapStop(reason string) (string, error) {
	switch sdk.StopReason(reason) {
	case sdk.StopReasonEndTurn, sdk.StopReasonStopSequence:
		return provider.FinishStop, nil
	case sdk.StopReasonMaxTokens, sdk.StopReasonModelContextWindowExceeded:
		return provider.FinishLength, nil
	case sdk.StopReasonRefusal:
		return provider.FinishContentFilter, nil
	default:
		return "", malformed(fmt.Errorf("unexpected stop reason %q", reason))
	}
}

// classify maps an SDK error to the normalized error. The SDK error itself is never
// wrapped when it is an API error: it holds the request and the raw response body.
func (a *Adapter) classify(ctx context.Context, err error) *provider.Error {
	if apiErr, ok := errors.AsType[*sdk.Error](err); ok {
		return a.fromAPIError(apiErr, apiErr.StatusCode)
	}
	if redirect, ok := errors.AsType[*redirectError](err); ok {
		return malformed(redirect)
	}
	if badResponseBody(err) && ctx.Err() == nil {
		return malformed(errors.New("decode response: invalid JSON"))
	}
	// A deadline or cancel wins; otherwise the provider was not reachable, and NotSent is
	// true only for a failed dial (errors.As finds the *net.OpError through the SDK's
	// ConnectionError and the *url.Error it wraps).
	return provider.FromTransport(ctx, name, err)
}

// redirectError is a 3xx answer. The http.Client of New does not follow it, and the SDK
// would treat a status below 400 as a success and try to decode its body.
type redirectError struct{ status int }

func (e *redirectError) Error() string {
	return fmt.Sprintf("claude api status %d: redirect not followed (the Claude API never redirects)", e.status)
}

// refuseRedirect is an SDK middleware that turns a 3xx answer into a redirectError, which
// classify maps to a final provider_error. The Location header is never part of the error.
func refuseRedirect(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err != nil || res.StatusCode < http.StatusMultipleChoices || res.StatusCode >= http.StatusBadRequest {
		return res, err
	}
	_ = res.Body.Close() // nothing in a redirect body is used
	return nil, &redirectError{status: res.StatusCode}
}

// sdkDecodeErrors are the messages the SDK gives a response body it read completely but
// cannot use (SDK v2.21.0, internal/requestconfig decode). The SDK reads the whole body
// before it decodes it, so even "unexpected EOF" here means a truncated JSON document, not
// a broken connection; a failed read is "error reading response body" and stays a
// transport error.
var sdkDecodeErrors = []string{
	"error parsing response json",
	"expected destination type of 'string' or '[]byte' for responses with content-type",
}

// badResponseBody reports whether err is a response body that is not valid JSON.
func badResponseBody(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return true
	}
	text := err.Error()
	for _, s := range sdkDecodeErrors {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// fromAPIError classifies an API error with the given status: the HTTP status of an error
// reply, or the status that matches the type of an error event in a stream.
func (a *Adapter) fromAPIError(apiErr *sdk.Error, status int) *provider.Error {
	var retryAfter, requestID string
	if apiErr.Response != nil {
		retryAfter = apiErr.Response.Header.Get("retry-after")
		requestID = apiErr.Response.Header.Get("request-id")
	}
	if requestID == "" {
		requestID = apiErr.RequestID
	}
	return a.fromStatus(status, string(apiErr.Type()), requestID, apiErr.Message, retryAfter)
}

// fromStatus is the one mapping from a Claude status (section 5 of the LGW-56 plan, and
// the README table) to the normalized error.
func (a *Adapter) fromStatus(status int, errType, requestID, message, retryAfter string) *provider.Error {
	msg := a.describe(status, errType, requestID, message)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		msg = "the gateway's Claude API credentials were rejected: " + msg
	case statusOverloaded:
		// A 529 reaches Anthropic but is refused before any work and is not billed, so a
		// repeat cannot cause a second paid call: NotSent (gateway.yaml retryable 503).
		e := provider.FromStatus(name, status, retryAfter, msg)
		e.Class, e.Retryable, e.NotSent = provider.ClassProviderUnavailable, true, true
		return e
	}
	// 429: rate_limited with Retry-After, which FromStatus marks NotSent (refused before
	// any work); other 5xx: retryable provider_error; other 4xx: final provider_error.
	return provider.FromStatus(name, status, retryAfter, msg)
}

// describe builds an error message from the status, the Claude error type, the request
// ID and the API's message, cut short. The key is removed in case the provider ever
// quotes it.
func (a *Adapter) describe(status int, errType, requestID, message string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "claude api status %d", status)
	if errType != "" {
		b.WriteString(" " + errType)
	}
	if requestID != "" {
		b.WriteString(" (request-id " + requestID + ")")
	}
	if message = a.scrub(message); message != "" {
		if r := []rune(message); len(r) > maxErrorText {
			message = string(r[:maxErrorText]) + "…"
		}
		b.WriteString(": " + message)
	}
	return a.scrub(b.String())
}

// scrub removes the API key from s.
func (a *Adapter) scrub(s string) string {
	if a.apiKey == "" {
		return s
	}
	return strings.ReplaceAll(s, a.apiKey, "[redacted]")
}

// statusForType returns the HTTP status that matches a Claude error type, for an error
// event in a stream, which arrives with the stream's 200.
func statusForType(errType string) int {
	switch errType {
	case errTypeInvalidRequest:
		return http.StatusBadRequest
	case errTypeAuthentication:
		return http.StatusUnauthorized
	case errTypeBilling:
		return http.StatusPaymentRequired
	case errTypePermission:
		return http.StatusForbidden
	case errTypeNotFound:
		return http.StatusNotFound
	case errTypeRequestTooBig:
		return http.StatusRequestEntityTooLarge
	case errTypeRateLimit:
		return http.StatusTooManyRequests
	case errTypeTimeout:
		return http.StatusGatewayTimeout
	case errTypeOverloaded:
		return statusOverloaded
	case errTypeAPI:
		return http.StatusInternalServerError
	default:
		// A type this code does not know: treat it as a server fault.
		return http.StatusInternalServerError
	}
}

// malformed is a response or request the gateway cannot use; repeating it will not help.
func malformed(err error) *provider.Error {
	return &provider.Error{Class: provider.ClassProviderError, Provider: name, Err: err}
}

// toInt converts a token count, clamped to [0, MaxInt32] like the usage columns.
func toInt(v int64) int {
	return int(min(max(v, 0), math.MaxInt32))
}
