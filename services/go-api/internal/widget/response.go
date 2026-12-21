package widget

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// The bodies of public.yaml.

type sessionLimits struct {
	MaxMessages      int64 `json:"max_messages"`
	MaxMessageLength int   `json:"max_message_length"`
}

type sessionBody struct {
	SessionID    uuid.UUID     `json:"session_id"`
	SessionToken string        `json:"session_token"`
	ExpiresAt    time.Time     `json:"expires_at"`
	Limits       sessionLimits `json:"limits"`
}

// source is a store.Source without version_id, which is not part of the API.
type source struct {
	Label      string    `json:"label"`
	DocumentID uuid.UUID `json:"document_id"`
	ChunkID    uuid.UUID `json:"chunk_id"`
	Title      string    `json:"title"`
	Section    *string   `json:"section"`
	URL        *string   `json:"url"`
	Available  bool      `json:"available"`
}

type modelInfo struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
}

// messageResult is MessageResult. Sources is omitted when nil, and [] when empty.
type messageResult struct {
	MessageID uuid.UUID       `json:"message_id"`
	Status    string          `json:"status"`
	Answer    *string         `json:"answer,omitempty"`
	Grounding string          `json:"grounding,omitempty"`
	Sources   []source        `json:"sources,omitzero"`
	Model     *modelInfo      `json:"model,omitempty"`
	Error     *apierror.Error `json:"error,omitempty"`
	RequestID uuid.UUID       `json:"request_id"`
	CreatedAt time.Time       `json:"created_at"`
}

type historyMessage struct {
	MessageID uuid.UUID       `json:"message_id"`
	Role      string          `json:"role"`
	Content   string          `json:"content"`
	Status    string          `json:"status"`
	Grounding string          `json:"grounding,omitempty"`
	Sources   []source        `json:"sources,omitzero"`
	Error     *apierror.Error `json:"error,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	RequestID uuid.UUID       `json:"request_id"`
}

type messageList struct {
	Messages []historyMessage `json:"messages"`
}

func newMessageResult(q store.Question) messageResult {
	result := messageResult{
		MessageID: q.ID,
		Status:    q.Status,
		RequestID: q.RequestID,
		CreatedAt: q.CreatedAt.UTC(),
	}
	if q.Answer != nil {
		result.Answer = &q.Answer.Content
		result.Grounding = q.Answer.Grounding
		result.Sources = newSources(q.Answer.Sources)
		result.Model = &modelInfo{Provider: q.Answer.ModelProvider, Name: q.Answer.ModelName}
		// The request that produced the answer, also on a replay.
		result.RequestID = q.Answer.RequestID
	}
	if q.Failure != nil {
		e := storedError(q.ID, *q.Failure)
		result.Error = &e
	}
	return result
}

func newHistoryMessage(m store.Message) historyMessage {
	message := historyMessage{
		MessageID: m.ID,
		Role:      m.Role,
		Content:   m.Content,
		Status:    m.Status,
		CreatedAt: m.CreatedAt.UTC(),
		RequestID: m.RequestID,
	}
	if m.Role == store.RoleAssistant {
		message.Grounding = m.Grounding
		message.Sources = newSources(m.Sources)
	}
	if m.Failure != nil {
		e := storedError(m.ID, *m.Failure)
		message.Error = &e
	}
	return message
}

// newSources never returns nil: the contract requires the list.
func newSources(stored []store.Source) []source {
	sources := make([]source, len(stored))
	for i, s := range stored {
		sources[i] = source{
			Label:      s.Label,
			DocumentID: s.DocumentID,
			ChunkID:    s.ChunkID,
			Title:      s.Title,
			Section:    s.Section,
			URL:        s.URL,
			Available:  s.Available,
		}
	}
	return sources
}

// storedError rebuilds the error answer of a failed question.
func storedError(questionID uuid.UUID, f store.Failure) apierror.Error {
	e := apierror.New(f.Status, f.Code, f.Retryable)
	if f.Status == http.StatusGatewayTimeout {
		// TimeoutErrorResponse requires it.
		e = e.With("message_id", questionID)
	}
	return e
}
