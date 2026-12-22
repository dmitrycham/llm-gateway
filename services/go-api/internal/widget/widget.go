// Package widget serves the page of the widget and its guest API (public.yaml, tag widget):
// sessions, questions and the history (spec §4.4, FR-01, ADR-004, ADR-006, ADR-009).
//
// Nothing here logs a question, an answer, a document title, a session token or an
// idempotency key.
package widget

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/token"
)

// storeTimeout bounds one step of a request in the database, the wait for a connection
// included.
const storeTimeout = 5 * time.Second

// Values of details.dependency.
const (
	dependencyPostgres  = "postgres"
	dependencyAIService = "ai-service"
)

var (
	// uuidPattern is the UUID form of public.yaml. uuid.Parse alone also accepts others.
	uuidPattern    = regexp.MustCompile(`^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$`)
	siteKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,62}$`)
)

// Store is the database of the handlers; *store.Store in production. Every method uses a
// connection only until it returns.
type Store interface {
	AllowedOrigins(ctx context.Context, siteKey string) ([]string, error)
	SiteID(ctx context.Context, siteKey string) (uuid.UUID, error)
	CreateSession(ctx context.Context, siteKey string, tokenHash []byte, ttl time.Duration) (store.NewSession, error)
	SessionByTokenHash(ctx context.Context, tokenHash []byte) (store.Session, error)
	StartQuestion(ctx context.Context, q store.NewQuestion) (store.Start, error)
	HistoryBefore(ctx context.Context, sessionID, questionID uuid.UUID, limit int) ([]store.Turn, error)
	CompleteQuestion(ctx context.Context, a store.NewAnswer) (store.Question, error)
	FailQuestion(ctx context.Context, questionID uuid.UUID, f store.Failure) error
	Question(ctx context.Context, sessionID, questionID uuid.UUID) (store.Question, error)
	Messages(ctx context.Context, sessionID uuid.UUID) ([]store.Message, error)
}

// Answerer answers a question; *aiservice.Client in production.
type Answerer interface {
	Generate(ctx context.Context, q aiservice.Request) (aiservice.Answer, error)
}

// Config holds the limits of the handlers.
type Config struct {
	// MessageDeadline is the handler deadline of a question.
	MessageDeadline time.Duration
	SessionTTL      time.Duration
	// HistoryMaxMessages is how many previous messages go to ai-service; 0 means none.
	HistoryMaxMessages int
	// SessionsPerMinute and SessionsPerDay limit the new sessions of a client IP on one site.
	SessionsPerMinute int
	SessionsPerDay    int
	// MessagesPerMinute limits the questions of a session, MessagesPerHour those of a client IP.
	MessagesPerMinute int
	MessagesPerHour   int
}

// limits are the rate limits of guests (spec §9.2).
type limits struct {
	sessionMinute, sessionDay ratelimit.Limit
	messageSession, messageIP ratelimit.Limit
}

// Handler serves the widget routes.
type Handler struct {
	store   Store
	ai      Answerer
	limiter ratelimit.Limiter
	clients *clientip.Resolver
	limits  limits
	cfg     Config
	logger  *slog.Logger
}

// New returns the handler. A nil db or ai means that it is not configured: every route then
// answers 503 dependency_unavailable. Pass a nil interface, not a nil pointer in one.
func New(db Store, ai Answerer, limiter ratelimit.Limiter, clients *clientip.Resolver, cfg Config,
	logger *slog.Logger,
) *Handler {
	return &Handler{
		store:   db,
		ai:      ai,
		limiter: limiter,
		clients: clients,
		limits: limits{
			sessionMinute:  ratelimit.Limit{Name: "session_minute", Capacity: cfg.SessionsPerMinute, Per: time.Minute},
			sessionDay:     ratelimit.Limit{Name: "session_day", Capacity: cfg.SessionsPerDay, Per: 24 * time.Hour},
			messageSession: ratelimit.Limit{Name: "message_session", Capacity: cfg.MessagesPerMinute, Per: time.Minute},
			messageIP:      ratelimit.Limit{Name: "message_ip", Capacity: cfg.MessagesPerHour, Per: time.Hour},
		},
		cfg:    cfg,
		logger: logger,
	}
}

// Routes registers the widget routes.
func (h *Handler) Routes(r chi.Router) {
	r.Get("/embed/{site_key}", h.embed)
	r.Post("/api/v1/sites/{site_key}/sessions", h.createSession)
	r.Get("/api/v1/sessions/{session_id}/messages", h.listMessages)
	r.Post("/api/v1/sessions/{session_id}/messages", h.sendMessage)
	r.Get("/api/v1/sessions/{session_id}/messages/{message_id}", h.getMessage)
}

// notConfigured is the answer without the database or ai-service settings. Retrying cannot
// help: somebody has to set them.
func notConfigured(dependency string) apierror.Error {
	return apierror.New(http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable, false).
		With("dependency", dependency)
}

// databaseError logs err and returns its answer. The errors of the store never hold the
// arguments of a query.
func (h *Handler) databaseError(ctx context.Context, err error) apierror.Error {
	h.logger.ErrorContext(ctx, "database error", "error", err)
	return apierror.New(http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable, true).
		With("dependency", dependencyPostgres)
}

// rateLimited answers a request that a limit refuses, and logs it without the client IP.
func (h *Handler) rateLimited(w http.ResponseWriter, r *http.Request, refused ratelimit.Decision, attrs ...slog.Attr) {
	h.logger.LogAttrs(r.Context(), slog.LevelInfo, "rate limited",
		append([]slog.Attr{slog.String("limit", refused.Limit)}, attrs...)...)
	apierror.Write(w, r, apierror.New(http.StatusTooManyRequests, apierror.CodeRateLimited, true).
		WithRetryAfter(refused.RetryAfterSeconds()))
}

// authorize finds the session of the token and checks the path against it, in the order of the
// contract: the token (401), the form of the path IDs (400), the session of the path (404).
// Another session is 404, so its existence is not revealed. It writes the error itself; ok is
// false then. The returned message ID is uuid.Nil on a route without one.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request) (session store.Session, messageID uuid.UUID, ok bool) {
	session, messageID, apiErr := h.checkAccess(r)
	if apiErr != nil {
		apierror.Write(w, r, *apiErr)
		return store.Session{}, uuid.Nil, false
	}
	return session, messageID, true
}

func (h *Handler) checkAccess(r *http.Request) (store.Session, uuid.UUID, *apierror.Error) {
	fail := func(e apierror.Error) (store.Session, uuid.UUID, *apierror.Error) {
		return store.Session{}, uuid.Nil, &e
	}
	if h.store == nil {
		// Without the database no token can be checked.
		return fail(notConfigured(dependencyPostgres))
	}
	sessionToken, ok := bearerToken(r)
	if !ok {
		return fail(apierror.New(http.StatusUnauthorized, apierror.CodeUnauthenticated, false))
	}
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	session, err := h.store.SessionByTokenHash(ctx, token.Hash(sessionToken))
	switch {
	case errors.Is(err, store.ErrSessionNotFound):
		return fail(apierror.New(http.StatusUnauthorized, apierror.CodeUnauthenticated, false))
	case err != nil:
		return fail(h.databaseError(r.Context(), err))
	case session.Expired:
		return fail(apierror.New(http.StatusUnauthorized, apierror.CodeSessionExpired, false))
	case h.ai == nil:
		return fail(notConfigured(dependencyAIService))
	}

	sessionID, ok := pathUUID(r, "session_id")
	if !ok {
		return fail(invalidPath("session_id"))
	}
	var messageID uuid.UUID
	if chi.URLParam(r, "message_id") != "" {
		if messageID, ok = pathUUID(r, "message_id"); !ok {
			return fail(invalidPath("message_id"))
		}
	}
	if sessionID != session.ID {
		return fail(notFound())
	}
	return session, messageID, nil
}

func notFound() apierror.Error {
	return apierror.New(http.StatusNotFound, apierror.CodeNotFound, false)
}

func invalidPath(parameter string) apierror.Error {
	return apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).With("parameter", parameter)
}

func pathUUID(r *http.Request, name string) (uuid.UUID, bool) {
	return parseUUID(chi.URLParam(r, name))
}

func parseUUID(s string) (uuid.UUID, bool) {
	if !uuidPattern.MatchString(s) {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(s)
	return id, err == nil
}

// bearerToken reads the session token. The scheme has no letter case (RFC 9110 11.1).
func bearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}
