// Package aiservice calls ai-service (internal-ai.yaml) for the answer to a question and for the
// upload of a document: a thin wrapper over the generated client that adds the token, the deadline
// and typed errors.
//
// It never repeats a call: only the gateway retries paid work (spec §4.2).
package aiservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiclient"
)

var (
	// ErrDeadline means that the deadline of the context passed, or that too little time was
	// left to call.
	ErrDeadline = errors.New("aiservice: the deadline expired")
	// ErrCanceled means that the caller gave up: its client closed the connection.
	ErrCanceled = errors.New("aiservice: the request was canceled")
	// ErrUnavailable means that there was no connection, or no readable answer.
	ErrUnavailable = errors.New("aiservice: unavailable")
)

// Error is an error answer of ai-service.
type Error struct {
	Status int
	// Code is error.code of the answer; empty when the body is not the error format.
	Code string
	// Retryable means that a retry with the same idempotency key can succeed.
	Retryable bool
	// RetryAfter is the Retry-After header in seconds; nil when there is none.
	RetryAfter *int
}

// Error has no text of the answer: ai-service's messages stay out of our logs and answers.
func (e *Error) Error() string {
	return fmt.Sprintf("aiservice: status %d, code %q", e.Status, e.Code)
}

// Turn is one previous message of the session; Role is user or assistant.
type Turn struct {
	Role    string
	Content string
}

// Request is one question. WorkspaceID, SiteID and SessionID come from the verified session,
// never from the client.
type Request struct {
	RequestID   string
	WorkspaceID uuid.UUID
	SiteID      uuid.UUID
	SessionID   uuid.UUID
	// KeyHash and RequestHash are the idempotency hashes as lowercase hex (ADR-009).
	KeyHash     string
	RequestHash string
	Message     string
	// History is oldest first, without the question itself.
	History []Turn
}

// Citation is one cited source.
type Citation struct {
	Label      string
	DocumentID uuid.UUID
	VersionID  uuid.UUID
	ChunkID    uuid.UUID
	Title      string
	Section    *string
}

// Answer is a successful answer.
type Answer struct {
	Text      string
	Grounding string
	Citations []Citation
	Provider  string
	Model     string
	// Replayed means that the gateway returned a stored result.
	Replayed bool
}

// Client calls ai-service.
type Client struct {
	api    aiclient.ClientWithResponsesInterface
	margin time.Duration
}

// New returns a client of the ai-service at baseURL. margin is subtracted from the time left
// until the deadline of the context, so ai-service gives up before the caller does.
// httpClient should have no timeout of its own: the deadline is the context's.
func New(baseURL, token string, margin time.Duration, httpClient *http.Client) (*Client, error) {
	authorize := func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	api, err := aiclient.NewClientWithResponses(baseURL,
		aiclient.WithHTTPClient(httpClient), aiclient.WithRequestEditorFn(authorize))
	if err != nil {
		return nil, fmt.Errorf("aiservice: new client: %w", err)
	}
	return &Client{api: api, margin: margin}, nil
}

// Generate asks for an answer, once. ctx must have a deadline. A failure is an *Error,
// ErrDeadline, ErrCanceled or ErrUnavailable, possibly wrapped.
func (c *Client) Generate(ctx context.Context, q Request) (Answer, error) {
	budget, err := c.budget(ctx)
	if err != nil {
		return Answer{}, err
	}
	history := make([]aiclient.HistoryMessage, len(q.History)) // [], not null
	for i, turn := range q.History {
		history[i] = aiclient.HistoryMessage{Role: aiclient.HistoryMessageRole(turn.Role), Content: turn.Content}
	}
	// No traceparent parameter: the transport injects the header.
	resp, err := c.api.GenerateChatAnswerWithResponse(ctx,
		&aiclient.GenerateChatAnswerParams{
			XRequestID:              q.RequestID,
			XRequestDeadlineMs:      budget,
			XIdempotencyKeyHash:     q.KeyHash,
			XIdempotencyRequestHash: q.RequestHash,
		},
		aiclient.GenerateRequest{
			WorkspaceId: q.WorkspaceID,
			SiteId:      q.SiteID,
			SessionId:   q.SessionID,
			Message:     q.Message,
			History:     history,
		})
	if err != nil {
		return Answer{}, callError(ctx, err)
	}
	if resp.StatusCode() != http.StatusOK {
		return Answer{}, answerError(resp.StatusCode(), resp.Body, resp.HTTPResponse.Header)
	}
	if resp.JSON200 == nil || !resp.JSON200.Grounding.Valid() {
		return Answer{}, fmt.Errorf("%w: unreadable answer", ErrUnavailable)
	}
	return newAnswer(resp.JSON200), nil
}

// budget is the X-Request-Deadline-Ms of a call: the time left until the deadline of ctx, minus the
// margin.
func (c *Client) budget(ctx context.Context) (int, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, errors.New("aiservice: the context has no deadline")
	}
	left := (time.Until(deadline) - c.margin).Milliseconds()
	if left < 1 {
		return 0, ErrDeadline
	}
	return int(left), nil
}

// callError maps a failed exchange: the deadline, a gone client, or no usable answer.
// The context decides, not err: the dialer's own timeout matches context.DeadlineExceeded too.
func callError(ctx context.Context, err error) error {
	// Read once: a deadline that fires between two reads would look like a canceled request.
	ctxErr := ctx.Err()
	switch {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return ErrDeadline
	case ctxErr != nil:
		return ErrCanceled
	}
	// A network operation with the same deadline can fail just before the context's timer fires.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return ErrDeadline
	}
	var transport *url.Error
	if errors.As(err, &transport) {
		// The inner error: the URL is configuration and may hold credentials.
		return fmt.Errorf("%w: %w", ErrUnavailable, transport.Err)
	}
	// Not wrapped: a decoding error may quote the answer.
	return fmt.Errorf("%w: unreadable answer", ErrUnavailable)
}

// answerError reads an error answer. Without the error format, a status that a retry can cure
// counts as no answer (a proxy, or a crashed ai-service); any other is an *Error without a code.
func answerError(status int, answer []byte, header http.Header) error {
	// The error answers of both operations have this form.
	var body aiclient.ErrorResponse
	if err := json.Unmarshal(answer, &body); err != nil || body.Error.Code == "" {
		if status == http.StatusConflict || status == http.StatusTooManyRequests || status >= http.StatusBadGateway {
			return fmt.Errorf("%w: unreadable answer with status %d", ErrUnavailable, status)
		}
		return &Error{Status: status}
	}
	return &Error{
		Status:     status,
		Code:       string(body.Error.Code),
		Retryable:  body.Error.Retryable,
		RetryAfter: retryAfter(header),
	}
}

// retryAfter reads Retry-After in whole seconds, the only form of the contract.
func retryAfter(h http.Header) *int {
	seconds, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || seconds < 0 {
		return nil
	}
	return &seconds
}

func newAnswer(body *aiclient.GenerateResponse) Answer {
	answer := Answer{
		Text:      storable(body.Answer),
		Grounding: string(body.Grounding),
		Citations: make([]Citation, len(body.Citations)),
		Provider:  storable(body.Provider),
		Model:     storable(body.Model),
		Replayed:  body.Replayed,
	}
	for i, c := range body.Citations {
		answer.Citations[i] = Citation{
			Label:      storable(c.Label),
			DocumentID: c.DocumentId,
			VersionID:  c.VersionId,
			ChunkID:    c.ChunkId,
			Title:      storable(c.TitleAtGeneration),
		}
		if c.Section != nil {
			section := storable(*c.Section)
			answer.Citations[i].Section = &section
		}
	}
	return answer
}

// storable removes NUL, which JSON can carry and PostgreSQL text and jsonb cannot: a paid
// answer must not be lost for it.
func storable(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}
