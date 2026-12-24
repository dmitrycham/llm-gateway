// Package provider defines the gateway's model-provider layer (spec §6, ADR-003).
//
// Gateway logic works with these types only; each adapter translates them to its
// provider's API, so no provider SDK or wire format leaks past the adapter.
package provider

import (
	"context"
	"time"
)

// Message roles accepted by adapters. ADR-013 allows these four on the public API.
const (
	RoleSystem    = "system"
	RoleDeveloper = "developer"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Finish reasons, as in the OpenAI API and gateway.yaml.
const (
	FinishStop          = "stop"
	FinishLength        = "length"
	FinishContentFilter = "content_filter"
)

// Usage sources (gateway.yaml UsageSource).
const (
	UsageFromProvider = "provider"
	UsageEstimated    = "estimated"
	UsageUnknown      = "unknown"
)

// Message is one chat message. Name is optional.
type Message struct {
	Role    string
	Content string
	Name    string
}

// ChatRequest is a chat completion request after routing: Model is the provider's own
// model name, not the public alias. Optional fields are nil (or empty) when the client
// did not set them; adapters send only the fields that are set (ADR-013). Temperature and
// PresencePenalty can also come from the catalog entry (Route.Entry.DefaultTemperature,
// DefaultPresencePenalty), when the client did not set them.
//
// The attempt deadline is the deadline of the context passed with the request.
type ChatRequest struct {
	Model            string
	Messages         []Message
	MaxOutputTokens  *int
	Temperature      *float64
	TopP             *float64
	PresencePenalty  *float64
	FrequencyPenalty *float64
	Stop             []string
	Seed             *int64
	// ReasoningEffort comes from the catalog entry (Route.Entry.ReasoningEffort), never
	// from the client (ADR-013). Empty means it is not sent and the provider default applies.
	ReasoningEffort string
	// DefaultMaxOutputTokens comes from the catalog entry (Route.Entry.DefaultMaxOutputTokens):
	// the output limit to send when MaxOutputTokens is nil. Zero means none. Only adapters
	// whose provider requires a limit (anthropic) use it. For a cloud model the handlers
	// always set MaxOutputTokens, because its budget reservation counts on the limit.
	DefaultMaxOutputTokens int
	// Operation is the usage label (condense, generate, or empty for external clients).
	Operation string
}

// Usage is the token count of one attempt.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheWriteTokens int
	CacheReadTokens  int
}

// ChatResult is the outcome of one successful attempt.
type ChatResult struct {
	Content      string
	Provider     string
	Model        string
	Usage        Usage
	UsageSource  string
	Latency      time.Duration
	FinishReason string
}

// ChatProvider is implemented by every chat adapter.
type ChatProvider interface {
	// Generate makes a non-streaming call.
	Generate(ctx context.Context, req ChatRequest) (ChatResult, error)
	// Stream starts a streaming call. An error here means no content was received.
	// The caller must Close the stream.
	Stream(ctx context.Context, req ChatRequest) (ChatStream, error)
}

// ChatStream is an open streaming response.
type ChatStream interface {
	// Recv returns the next text delta. It returns io.EOF only after a complete stream
	// (the provider sent a finish reason); a stream that ends any other way returns an
	// error wrapping ErrStreamBroken.
	Recv() (string, error)
	// Result returns the totals of the stream. It is valid only after Recv returned io.EOF.
	Result() ChatResult
	// Close releases the connection. It is safe to call more than once.
	Close() error
}

// EmbeddingRequest is an embedding call after routing: Model is the provider's own model
// name. Dimensions is the expected vector length (mock generates this length; real
// adapters reject a response that does not match it).
//
// The attempt deadline is the deadline of the context passed with the request.
type EmbeddingRequest struct {
	Model      string
	Texts      []string
	Dimensions int
	// Operation is the usage label (embed_query or embed_document).
	Operation string
}

// EmbeddingResult is the outcome of one successful embedding attempt.
// Vectors[i] is the embedding of Texts[i], and every vector has length Dimensions.
type EmbeddingResult struct {
	Vectors     [][]float64
	Provider    string
	Model       string
	Dimensions  int
	Usage       Usage
	UsageSource string
	Latency     time.Duration
}

// EmbeddingProvider is implemented by every embedding adapter (spec §6).
type EmbeddingProvider interface {
	Embed(ctx context.Context, req EmbeddingRequest) (EmbeddingResult, error)
}
