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
//
// The ID will become the stored generation's ID with idempotency (ADR-009); until then
// it is a fresh UUIDv7, unique across requests.
func newCompletion(alias string, res provider.ChatResult, now time.Time) completion {
	return completion{
		ID:      "chatcmpl-" + uuid.Must(uuid.NewV7()).String(),
		Object:  "chat.completion",
		Created: now.Unix(),
		Model:   alias,
		Choices: []choice{{
			Message:      message{Role: provider.RoleAssistant, Content: res.Content},
			FinishReason: res.FinishReason,
		}},
		Usage: usage{
			PromptTokens:     res.Usage.InputTokens,
			CompletionTokens: res.Usage.OutputTokens,
			TotalTokens:      res.Usage.InputTokens + res.Usage.OutputTokens,
		},
	}
}
