// Package ollama is the chat adapter for a local Ollama server. It calls Ollama's
// OpenAI-compatible endpoint, POST /v1/chat/completions, and maps the request fields as
// in the ADR-013 field table.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

const (
	name           = catalog.ProviderOllama
	chatPath       = "/v1/chat/completions"
	embeddingsPath = "/v1/embeddings"
	dialTimeout    = 5 * time.Second
	maxBody        = 4 << 20  // a plain chat response; answers are a few KB
	maxEmbedBody   = 32 << 20 // an embedding batch; covers up to 64 vectors of 16000 dims
	maxErrorBody   = 64 << 10 // an error response; only the message is kept
	maxErrorText   = 200
)

// Adapter is the Ollama chat and embedding adapter.
type Adapter struct {
	baseURL string
	client  *http.Client
}

// New returns an adapter for the Ollama server at baseURL (for example
// http://host.docker.internal:11434). A nil transport means a default one with a dial
// timeout. The client has no overall timeout: the request context's deadline bounds the
// whole call, a stream included.
func New(baseURL string, transport http.RoundTripper) *Adapter {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // stdlib default
		t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
		transport = t
	}
	return &Adapter{
		baseURL: strings.TrimRight(baseURL, "/"),
		// Client spans make every provider call visible in the request's trace (ADR-011).
		client: &http.Client{Transport: otelhttp.NewTransport(transport)},
	}
}

// Generate implements provider.ChatProvider.
func (a *Adapter) Generate(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	start := time.Now()
	resp, err := a.post(ctx, req, false)
	if err != nil {
		return provider.ChatResult{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return provider.ChatResult{}, readError(ctx, err)
	}
	if len(body) > maxBody {
		return provider.ChatResult{}, malformed(fmt.Errorf("response larger than %d bytes", maxBody))
	}
	var out wireResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return provider.ChatResult{}, malformed(fmt.Errorf("decode response: %w", err))
	}
	if len(out.Choices) == 0 {
		return provider.ChatResult{}, malformed(errors.New("response has no choices"))
	}
	finish, err := mapFinish(out.Choices[0].FinishReason)
	if err != nil {
		return provider.ChatResult{}, err
	}
	res := provider.ChatResult{
		Content:      out.Choices[0].Message.Content,
		Provider:     name,
		Model:        req.Model,
		Latency:      time.Since(start),
		FinishReason: finish,
	}
	res.Usage, res.UsageSource = mapUsage(out.Usage)
	return res, nil
}

// Stream implements provider.ChatProvider.
func (a *Adapter) Stream(ctx context.Context, req provider.ChatRequest) (provider.ChatStream, error) {
	start := time.Now()
	// Close cancels this context, which aborts a read that is blocked on the body.
	ctx, cancel := context.WithCancel(ctx)
	resp, err := a.post(ctx, req, true) //nolint:bodyclose // the stream owns the body; Close closes it
	if err != nil {
		cancel()
		return nil, err
	}
	return &stream{
		ctx: ctx, cancel: cancel, body: resp.Body, events: newSSEReader(resp.Body),
		model: req.Model, start: start,
	}, nil
}

// Embed implements provider.EmbeddingProvider via Ollama's OpenAI-compatible
// POST /v1/embeddings endpoint. It verifies vector count, index uniqueness/bounds,
// finiteness and expected dimensions before returning.
func (a *Adapter) Embed(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
	start := time.Now()
	resp, err := a.postJSON(ctx, embeddingsPath, req.Model, wireEmbedRequest{Model: req.Model, Input: req.Texts}, false)
	if err != nil {
		return provider.EmbeddingResult{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedBody+1))
	if err != nil {
		return provider.EmbeddingResult{}, readError(ctx, err)
	}
	if len(body) > maxEmbedBody {
		return provider.EmbeddingResult{}, malformed(fmt.Errorf("response larger than %d bytes", maxEmbedBody))
	}
	var out wireEmbedResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return provider.EmbeddingResult{}, malformed(fmt.Errorf("decode response: %w", err))
	}
	if len(out.Data) != len(req.Texts) {
		return provider.EmbeddingResult{}, malformed(fmt.Errorf("got %d vectors for %d texts", len(out.Data), len(req.Texts)))
	}

	vectors := make([][]float64, len(req.Texts))
	seen := make([]bool, len(req.Texts))
	dims := req.Dimensions
	for _, item := range out.Data {
		if item.Index < 0 || item.Index >= len(req.Texts) {
			return provider.EmbeddingResult{}, malformed(fmt.Errorf("vector index %d out of range [0, %d)", item.Index, len(req.Texts)))
		}
		if seen[item.Index] {
			return provider.EmbeddingResult{}, malformed(fmt.Errorf("duplicate vector index %d", item.Index))
		}
		if len(item.Embedding) == 0 {
			return provider.EmbeddingResult{}, malformed(fmt.Errorf("vector %d is empty", item.Index))
		}
		if dims == 0 {
			dims = len(item.Embedding)
		} else if len(item.Embedding) != dims {
			return provider.EmbeddingResult{}, malformed(fmt.Errorf("vector %d has %d dimensions, want %d", item.Index, len(item.Embedding), dims))
		}
		vec := make([]float64, len(item.Embedding))
		for j, ptr := range item.Embedding {
			if ptr == nil {
				return provider.EmbeddingResult{}, malformed(fmt.Errorf("vector %d[%d] is null", item.Index, j))
			}
			v := *ptr
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return provider.EmbeddingResult{}, malformed(fmt.Errorf("vector %d contains non-finite value", item.Index))
			}
			vec[j] = v
		}
		seen[item.Index] = true
		vectors[item.Index] = vec
	}

	res := provider.EmbeddingResult{
		Vectors:     vectors,
		Provider:    name,
		Model:       req.Model,
		Dimensions:  dims,
		UsageSource: provider.UsageUnknown,
		Latency:     time.Since(start),
	}
	if out.Usage != nil {
		res.Usage = provider.Usage{InputTokens: out.Usage.PromptTokens}
		res.UsageSource = provider.UsageFromProvider
	}
	return res, nil
}

// post sends a chat request and returns a 200 response; any other outcome is a
// normalized error, and the body is already closed.
func (a *Adapter) post(ctx context.Context, req provider.ChatRequest, stream bool) (*http.Response, error) {
	return a.postJSON(ctx, chatPath, req.Model, toWire(req, stream), stream)
}

func (a *Adapter) postJSON(ctx context.Context, path, model string, body any, acceptSSE bool) (*http.Response, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &provider.Error{Class: provider.ClassProviderError, Provider: name, Err: err}
	}
	// a.baseURL comes from the operator's config (GATEWAY_OLLAMA_BASE_URL), never from a request.
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+path, bytes.NewReader(payload)) //nolint:gosec // G704: see above
	if err != nil {
		return nil, &provider.Error{Class: provider.ClassProviderError, Provider: name, Err: err}
	}
	hreq.Header.Set("Content-Type", "application/json")
	if acceptSSE {
		hreq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := a.client.Do(hreq) //nolint:gosec // G704: the URL is configured, see above
	if err != nil {
		return nil, provider.FromTransport(ctx, name, err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody)) // best effort: only the message
	msg := errorText(errBody)
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		// Usually a model that has not been pulled: say which one.
		msg = fmt.Sprintf("model %q: %s", model, msg)
	}
	return nil, provider.FromStatus(name, resp.StatusCode, resp.Header.Get("Retry-After"), msg)
}

// toWire maps the request as in the ADR-013 table: developer messages become system
// messages, and optional fields are sent only when set.
func toWire(req provider.ChatRequest, stream bool) wireRequest {
	msgs := make([]wireMessage, len(req.Messages))
	for i, m := range req.Messages {
		role := m.Role
		if role == provider.RoleDeveloper {
			role = provider.RoleSystem
		}
		msgs[i] = wireMessage{Role: role, Content: m.Content, Name: m.Name}
	}
	w := wireRequest{
		Model:            req.Model,
		Messages:         msgs,
		Stream:           stream,
		MaxTokens:        req.MaxOutputTokens,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		PresencePenalty:  req.PresencePenalty,
		FrequencyPenalty: req.FrequencyPenalty,
		Stop:             req.Stop,
		Seed:             req.Seed,
		ReasoningEffort:  req.ReasoningEffort,
	}
	if stream {
		// Always ask for usage, so every streamed attempt records its tokens.
		w.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	return w
}

func mapFinish(reason string) (string, error) {
	switch reason {
	case provider.FinishStop, provider.FinishLength, provider.FinishContentFilter:
		return reason, nil
	default:
		// tool_calls and the like: the gateway never asks for them, so this is a provider fault.
		return "", malformed(fmt.Errorf("unexpected finish reason %q", reason))
	}
}

func mapUsage(u *wireUsage) (provider.Usage, string) {
	if u == nil {
		// Never invented (ADR-013); estimation comes with budgets in Stage 5.
		return provider.Usage{}, provider.UsageUnknown
	}
	return provider.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}, provider.UsageFromProvider
}

// malformed is a response the gateway cannot use; repeating the request will not fix it.
func malformed(err error) *provider.Error {
	return &provider.Error{Class: provider.ClassProviderError, Provider: name, Err: err}
}

// readError classifies a failure to read a plain response body.
func readError(ctx context.Context, err error) *provider.Error {
	if e := provider.FromContext(ctx, name); e != nil {
		e.Err = err
		return e
	}
	return &provider.Error{Class: provider.ClassProviderError, Retryable: true, Provider: name, Err: err}
}

// errorText extracts the error message from an OpenAI-style ({"error":{"message":…}})
// or Ollama-native ({"error":"…"}) body, cut to a short length for logs.
func errorText(body []byte) string {
	var w struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &w) != nil || len(w.Error) == 0 {
		return ""
	}
	var msg string
	if json.Unmarshal(w.Error, &msg) != nil {
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(w.Error, &obj) != nil {
			return ""
		}
		msg = obj.Message
	}
	if r := []rune(msg); len(r) > maxErrorText {
		msg = string(r[:maxErrorText]) + "…"
	}
	return msg
}
