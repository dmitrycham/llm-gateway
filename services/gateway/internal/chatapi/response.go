package chatapi

import (
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// completion is gateway.yaml ChatCompletion.
type completion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   usage    `json:"usage"`
}

type choice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
	// Logprobs is always null: log probabilities are not supported.
	Logprobs *struct{} `json:"logprobs"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// newCompletion builds the response for alias, the model name the client sent. The
// contract makes usage required, so an unknown usage is sent as zeros.
func newCompletion(alias string, res provider.ChatResult, now time.Time) completion {
	return completion{
		ID:      newCompletionID(),
		Object:  "chat.completion",
		Created: now.Unix(),
		Model:   alias,
		Choices: []choice{{
			Message:      message{Role: provider.RoleAssistant, Content: res.Content},
			FinishReason: res.FinishReason,
		}},
		Usage: newUsage(res.Usage),
	}
}

// newCompletionID returns the ID of one response, shared by all chunks of a stream.
// It will become the stored generation's ID with idempotency (ADR-009); until then it
// is a fresh UUIDv7, unique across requests.
func newCompletionID() string {
	return "chatcmpl-" + uuid.Must(uuid.NewV7()).String()
}

// newUsage converts provider counts; counts the provider did not report stay zero.
// prompt_tokens is the whole input, cache writes and reads included, as OpenAI counts it
// (its cached tokens are part of prompt_tokens); the usage row keeps them apart.
func newUsage(u provider.Usage) usage {
	prompt := u.InputTokens + u.CacheWriteTokens + u.CacheReadTokens
	return usage{
		PromptTokens:     prompt,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      prompt + u.OutputTokens,
	}
}
