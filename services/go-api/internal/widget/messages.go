package widget

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	idempotencyKeyHeader = "Idempotency-Key"
	// lockMargin is how much longer than the handler deadline a run holds its question
	// (spec §10).
	lockMargin = 30 * time.Second
	// maxLockRetryAfter bounds Retry-After of a question that another run holds: the lock ends
	// long after most runs do.
	maxLockRetryAfter = 5
	// defaultRetryAfter is sent when the contract requires Retry-After and ai-service gave none.
	defaultRetryAfter = 5
	// acceptedRetryAfter is the polling interval of a question that is still accepted.
	acceptedRetryAfter = "2"
)

// Outcomes in the log line of a question; an error is logged with its code instead.
const (
	outcomeCompleted = "completed"
	outcomeReplayed  = "replayed"
)

// outcome is the end of one sendMessage request: the question on success, else apiErr.
type outcome struct {
	question store.Question
	apiErr   *apierror.Error
	replayed bool
	// The rest is only for the log line.
	aiReplayed bool
	aiStatus   int
	cause      error
}

func failed(questionID uuid.UUID, e apierror.Error) outcome {
	return outcome{question: store.Question{ID: questionID}, apiErr: &e}
}

// sendMessage answers a question synchronously (ADR-004). The idempotency key makes a retry
// safe: it gets the stored answer, here or from the gateway (ADR-009).
func (h *Handler) sendMessage(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.MessageDeadline)
	defer cancel()

	session, _, ok := h.authorize(w, r)
	if !ok {
		return
	}
	// Before the key, so a repeated question counts too. A refused one is not stored.
	if decision := h.limiter.Allow(ctx,
		ratelimit.Check{Limit: h.limits.messageSession, Key: session.ID.String()},
		ratelimit.Check{Limit: h.limits.messageIP, Key: h.clients.Key(r)},
	); !decision.OK {
		h.rateLimited(w, r, decision, slog.String("session_id", session.ID.String()))
		return
	}
	keys := r.Header.Values(idempotencyKeyHeader)
	if len(keys) != 1 || !uuidPattern.MatchString(keys[0]) {
		apierror.Write(w, r, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).
			With("header", idempotencyKeyHeader))
		return
	}
	body, apiErr := jsonbody.Read(w, r, maxMessageBody, messageTooLong())
	if apiErr != nil {
		apierror.Write(w, r, *apiErr)
		return
	}
	message, apiErr := parseMessage(body)
	if apiErr != nil {
		apierror.Write(w, r, *apiErr)
		return
	}

	result := h.ask(ctx, session, keys[0], message)
	h.logOutcome(ctx, session, result, time.Since(started))
	if result.apiErr != nil {
		apierror.Write(w, r, *result.apiErr)
		return
	}
	apierror.WriteJSON(w, http.StatusOK, newMessageResult(result.question))
}

// ask finds or starts the question of the key, and runs it when nobody else has.
func (h *Handler) ask(ctx context.Context, session store.Session, key, message string) outcome {
	requestID, err := uuid.Parse(requestid.FromContext(ctx))
	if err != nil {
		return internalError(uuid.Nil, errors.New("no request ID in the context"))
	}
	bodyHash, err := requestHash(message)
	if err != nil {
		return internalError(uuid.Nil, err)
	}
	question := store.NewQuestion{
		SessionID:   session.ID,
		KeyHash:     keyHash(session.ID, key),
		RequestHash: bodyHash,
		Content:     message,
		RequestID:   requestID,
		LockFor:     h.cfg.MessageDeadline + lockMargin,
	}
	storeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	start, err := h.store.StartQuestion(storeCtx, question)
	switch {
	case errors.Is(err, store.ErrSessionNotFound):
		// Deleted after the token check.
		return failed(uuid.Nil, apierror.New(http.StatusUnauthorized, apierror.CodeUnauthenticated, false))
	case err != nil:
		return failed(uuid.Nil, h.databaseError(ctx, err))
	}

	id := start.Question.ID
	switch start.State {
	case store.StartRun:
		return h.run(ctx, session, start.Question, question)
	case store.StartCompleted:
		return outcome{question: start.Question, replayed: true}
	case store.StartFailed:
		return failed(id, replayedError(start.Question))
	case store.StartInProgress:
		wait := min(max(int(math.Ceil(start.LockLeft.Seconds())), 1), maxLockRetryAfter)
		return failed(id, apierror.New(http.StatusConflict, apierror.CodeRequestInProgress, true).
			WithRetryAfter(wait))
	case store.StartKeyReused:
		return failed(id, apierror.New(http.StatusUnprocessableEntity, apierror.CodeIdempotencyKeyReuse, false))
	case store.StartLimitReached:
		return failed(id, apierror.New(http.StatusTooManyRequests, apierror.CodeBudgetExceeded, false).
			With("scope", "session"))
	case store.StartSessionExpired:
		return failed(id, apierror.New(http.StatusUnauthorized, apierror.CodeSessionExpired, false))
	}
	return internalError(id, errors.New("unknown start state"))
}

// run asks ai-service for the answer and stores the outcome. No database connection is held
// during the call.
func (h *Handler) run(ctx context.Context, session store.Session, question store.Question, asked store.NewQuestion,
) outcome {
	history, err := h.history(ctx, session.ID, question.ID)
	if err != nil {
		if ctx.Err() != nil {
			return h.fail(ctx, question.ID, timeoutError(question.ID), err)
		}
		return h.fail(ctx, question.ID, h.databaseError(ctx, err), nil)
	}
	answer, err := h.ai.Generate(ctx, aiservice.Request{
		RequestID:   asked.RequestID.String(),
		WorkspaceID: session.WorkspaceID,
		SiteID:      session.SiteID,
		SessionID:   session.ID,
		KeyHash:     hex.EncodeToString(asked.KeyHash),
		RequestHash: hex.EncodeToString(asked.RequestHash),
		Message:     asked.Content,
		History:     history,
	})
	if err != nil {
		return h.fail(ctx, question.ID, answerError(question.ID, err), err)
	}

	// Not the request's context: the answer is paid, so it is stored even if the client has just
	// left or the deadline has just passed.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	completed, err := h.store.CompleteQuestion(finishCtx, store.NewAnswer{
		SessionID:   session.ID,
		WorkspaceID: session.WorkspaceID,
		QuestionID:  question.ID,
		Answer: store.Answer{
			Content:       answer.Text,
			Grounding:     answer.Grounding,
			Sources:       snapshot(answer.Citations),
			ModelProvider: answer.Provider,
			ModelName:     answer.Model,
			RequestID:     asked.RequestID,
		},
	})
	if err != nil {
		// The question stays accepted: a retry after the lock gets the answer from the gateway.
		result := failed(question.ID, h.databaseError(ctx, err))
		result.aiStatus = http.StatusOK
		return result
	}
	return outcome{question: completed, aiReplayed: answer.Replayed, aiStatus: http.StatusOK}
}

// history returns the previous messages that ai-service gets.
func (h *Handler) history(ctx context.Context, sessionID, questionID uuid.UUID) ([]aiservice.Turn, error) {
	if h.cfg.HistoryMaxMessages == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	stored, err := h.store.HistoryBefore(ctx, sessionID, questionID, h.cfg.HistoryMaxMessages)
	if err != nil {
		return nil, err //nolint:wrapcheck // the store has wrapped it
	}
	turns := make([]aiservice.Turn, len(stored))
	for i, turn := range stored {
		turns[i] = aiservice.Turn{Role: turn.Role, Content: turn.Content}
	}
	return turns, nil
}

// fail stores the failure of the question, so it never stays accepted after an error answer.
// The exception is a 409: another run is live in the gateway, and the state of the key stays
// (public.yaml, sendMessage).
func (h *Handler) fail(ctx context.Context, questionID uuid.UUID, e apierror.Error, cause error) outcome {
	result := failed(questionID, e)
	result.cause = cause
	var aiErr *aiservice.Error
	if errors.As(cause, &aiErr) {
		result.aiStatus = aiErr.Status
	}
	if e.Status == http.StatusConflict {
		return result
	}
	// After the deadline, or when the client has left, the request's context is done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	failure := store.Failure{Code: e.Code, Retryable: e.Retryable, Status: e.Status}
	if err := h.store.FailQuestion(ctx, questionID, failure); err != nil {
		// The lock ends the run instead. The client still gets the first error.
		h.logger.ErrorContext(ctx, "could not store the failure of a question",
			"message_id", questionID.String(), "error", err)
	}
	return result
}

// snapshot is what the database keeps of the citations (FR-04). go-api cannot check yet whether
// a document still exists, and knows no URL for it.
func snapshot(citations []aiservice.Citation) []store.Source {
	sources := make([]store.Source, len(citations))
	for i, c := range citations {
		sources[i] = store.Source{
			Label:      c.Label,
			DocumentID: c.DocumentID,
			VersionID:  c.VersionID,
			ChunkID:    c.ChunkID,
			Title:      c.Title,
			Section:    c.Section,
			Available:  true,
		}
	}
	return sources
}

// answerError maps a failed call of ai-service to the public answer. retryable is the flag of
// ai-service: it already means that a retry with the same key can succeed.
func answerError(questionID uuid.UUID, err error) apierror.Error {
	var aiErr *aiservice.Error
	switch {
	case errors.Is(err, aiservice.ErrDeadline), errors.Is(err, aiservice.ErrCanceled):
		return timeoutError(questionID)
	case errors.Is(err, aiservice.ErrUnavailable):
		return apierror.New(http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable, true).
			With("dependency", dependencyAIService)
	case !errors.As(err, &aiErr):
		return apierror.New(http.StatusInternalServerError, apierror.CodeInternalError, false)
	}

	type answer struct {
		status int
		code   string
	}
	e := apierror.New(aiErr.Status, aiErr.Code, aiErr.Retryable)
	switch (answer{aiErr.Status, aiErr.Code}) {
	case answer{http.StatusConflict, apierror.CodeRequestInProgress}:
		e.Retryable = true
		return e.WithRetryAfter(retryAfterOr(aiErr, defaultRetryAfter))
	case answer{http.StatusUnprocessableEntity, apierror.CodeIdempotencyKeyReuse}:
		e.Retryable = false
		return e
	case answer{http.StatusTooManyRequests, apierror.CodeRateLimited}:
		return e.WithRetryAfter(retryAfterOr(aiErr, defaultRetryAfter))
	case answer{http.StatusTooManyRequests, apierror.CodeBudgetExceeded},
		answer{http.StatusServiceUnavailable, apierror.CodeProviderUnavailable}:
		e.RetryAfter = aiErr.RetryAfter
		return e
	case answer{http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable}:
		e.RetryAfter = aiErr.RetryAfter
		return e.With("dependency", dependencyAIService)
	case answer{http.StatusBadGateway, apierror.CodeProviderError}:
		return e
	case answer{http.StatusGatewayTimeout, apierror.CodeTimeout}:
		return timeoutError(questionID)
	}
	// A wrong token, or a request that ai-service refuses: a bug or a setting, not the client.
	return apierror.New(http.StatusInternalServerError, apierror.CodeInternalError, false)
}

func retryAfterOr(e *aiservice.Error, seconds int) int {
	if e.RetryAfter == nil {
		return seconds
	}
	return *e.RetryAfter
}

// timeoutError is TimeoutErrorResponse. The widget reads the state of the question with the ID.
func timeoutError(questionID uuid.UUID) apierror.Error {
	return apierror.New(http.StatusGatewayTimeout, apierror.CodeTimeout, true).With("message_id", questionID)
}

// replayedError is the stored error of a question that failed for good.
func replayedError(q store.Question) apierror.Error {
	e := storedError(q.ID, *q.Failure)
	if e.Code == apierror.CodeDependencyUnavailable {
		// Only ai-service gives this code with retryable false; a database error is retryable.
		return e.With("dependency", dependencyAIService)
	}
	return e
}

func internalError(questionID uuid.UUID, cause error) outcome {
	result := failed(questionID, apierror.New(http.StatusInternalServerError, apierror.CodeInternalError, false))
	result.cause = cause
	return result
}

// logOutcome writes the one log line of a question. The handler of the logger adds request_id.
func (h *Handler) logOutcome(ctx context.Context, session store.Session, o outcome, latency time.Duration) {
	name, level := outcomeCompleted, slog.LevelInfo
	switch {
	case o.apiErr != nil:
		name = o.apiErr.Code
		switch {
		case o.apiErr.Status == http.StatusInternalServerError:
			level = slog.LevelError
		case o.apiErr.Status > http.StatusInternalServerError:
			level = slog.LevelWarn
		}
	case o.replayed:
		name = outcomeReplayed
	}
	attrs := []slog.Attr{
		slog.String("session_id", session.ID.String()),
		slog.String("outcome", name),
		slog.Int64("latency_ms", latency.Milliseconds()),
	}
	if o.question.ID != uuid.Nil {
		attrs = append(attrs, slog.String("message_id", o.question.ID.String()))
	}
	if o.question.Answer != nil {
		attrs = append(attrs, slog.String("grounding", o.question.Answer.Grounding))
	}
	// Only when ai-service answered in this request.
	if o.aiStatus != 0 {
		attrs = append(attrs, slog.Int("ai_status", o.aiStatus), slog.Bool("ai_replayed", o.aiReplayed))
	}
	if o.cause != nil {
		attrs = append(attrs, slog.Any("error", o.cause))
	}
	h.logger.LogAttrs(ctx, level, "question", attrs...)
}

// listMessages returns the history of the session, oldest first.
func (h *Handler) listMessages(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	stored, err := h.store.Messages(ctx, session.ID)
	if err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
		return
	}
	list := messageList{Messages: make([]historyMessage, len(stored))}
	for i, m := range stored {
		list.Messages[i] = newHistoryMessage(m)
	}
	apierror.WriteJSON(w, http.StatusOK, list)
}

// getMessage returns the state of one question, for the recovery after a client timeout
// (ADR-004).
func (h *Handler) getMessage(w http.ResponseWriter, r *http.Request) {
	session, messageID, ok := h.authorize(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	question, err := h.store.Question(ctx, session.ID, messageID)
	if errors.Is(err, store.ErrMessageNotFound) {
		apierror.Write(w, r, notFound())
		return
	}
	if err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
		return
	}
	if question.Status == store.StatusAccepted {
		w.Header().Set("Retry-After", acceptedRetryAfter)
	}
	apierror.WriteJSON(w, http.StatusOK, newMessageResult(question))
}
