package ollama

import "encoding/json"

// Wire types of the OpenAI-compatible API, limited to the fields the gateway uses.
// Pointer fields with omitempty are sent only when set, so 0 is still sent.

type wireMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireRequest struct {
	Model            string         `json:"model"`
	Messages         []wireMessage  `json:"messages"`
	Stream           bool           `json:"stream"`
	StreamOptions    *streamOptions `json:"stream_options,omitempty"`
	MaxTokens        *int           `json:"max_tokens,omitempty"`
	Temperature      *float64       `json:"temperature,omitempty"`
	TopP             *float64       `json:"top_p,omitempty"`
	PresencePenalty  *float64       `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float64       `json:"frequency_penalty,omitempty"`
	Stop             []string       `json:"stop,omitempty"`
	Seed             *int64         `json:"seed,omitempty"`
	// ReasoningEffort "none" turns thinking off on models whose thinking is only on or off.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type wireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type wireResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
}

// wireChunk is one streamed event. Reasoning (thinking) deltas arrive in their own
// field and are not decoded: they are never sent to clients (ADR-013).
type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage      `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type wireEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type wireEmbedItem struct {
	Index int `json:"index"`
	// Pointer elements keep JSON null distinguishable from numeric 0 during validation.
	Embedding []*float64 `json:"embedding"`
}

type wireEmbedUsage struct {
	PromptTokens int `json:"prompt_tokens"`
}

type wireEmbedResponse struct {
	Data  []wireEmbedItem `json:"data"`
	Usage *wireEmbedUsage `json:"usage"`
}
