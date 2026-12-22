// Package adminauth serves the login of administrators (public.yaml, tag auth): a session cookie
// that scripts cannot read, and a CSRF token for every changing request (spec FR-02, §9.1). Its
// middleware protects the admin API.
//
// Nothing here logs an email, a password, a cookie or a CSRF token, and no error holds one.
package adminauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/token"
)

// storeTimeout bounds one step of a request in the database, the wait for a connection
// included.
const storeTimeout = 5 * time.Second

// Rate limits of the login: loginIP is per client IP, loginAccount per IP and email together. An
// email alone has no limit: anybody could then lock its administrator out.
var (
	loginIP      = ratelimit.Limit{Name: "login_ip", Capacity: 20, Per: time.Minute}
	loginAccount = ratelimit.Limit{Name: "login_account", Capacity: 5, Per: time.Minute}
)

const (
	// maxChecks is how many password checks run at once: each one keeps a CPU busy.
	maxChecks = 4
	// maxCheckWait is how long a login waits for its check to start.
	maxCheckWait = 2 * time.Second
	// limitPasswordChecks is the name of this limit in the log line of a refused login.
	limitPasswordChecks = "password_checks"
)

// dependencyPostgres is the value of details.dependency.
const dependencyPostgres = "postgres"

// Outcomes in the log line of a login.
const (
	outcomeOK               = "ok"
	outcomeWrongCredentials = "wrong_credentials" //nolint:gosec // G101: a word for the log, not a credential
	outcomeRateLimited      = "rate_limited"
)

// Store is the database of the handlers; *store.Store in production. Every method uses a
// connection only until it returns.
type Store interface {
	AdminByEmail(ctx context.Context, email string) (store.AdminCredentials, error)
	CreateAdminSession(ctx context.Context, userID uuid.UUID, tokenHash []byte, ttl time.Duration) (store.AdminSession, error)
	AdminSessionByTokenHash(ctx context.Context, tokenHash []byte) (store.AdminSession, error)
	DeleteAdminSession(ctx context.Context, sessionID uuid.UUID) error
}

// Config holds the settings of the handlers.
type Config struct {
	SessionTTL time.Duration
	// AdminUIOrigin may send requests besides our own origin; empty means none.
	AdminUIOrigin string
}

// Handler serves the auth routes.
type Handler struct {
	store   Store
	limiter ratelimit.Limiter
	clients *clientip.Resolver
	cfg     Config
	logger  *slog.Logger
	// checks holds one element per running password check.
	checks chan struct{}
}

// New returns the handler. A nil db means that it is not configured: every route then answers
// 503 dependency_unavailable. Pass a nil interface, not a nil pointer in one.
func New(db Store, limiter ratelimit.Limiter, clients *clientip.Resolver, cfg Config, logger *slog.Logger) *Handler {
	return &Handler{
		store:   db,
		limiter: limiter,
		clients: clients,
		cfg:     cfg,
		logger:  logger,
		checks:  make(chan struct{}, maxChecks),
	}
}

// Routes registers the auth routes.
func (h *Handler) Routes(r chi.Router) {
	r.Post("/api/v1/auth/login", h.login)
	r.With(h.RequireSession).Get("/api/v1/auth/session", h.session)
	r.With(h.RequireSession, h.RequireCSRF).Post("/api/v1/auth/logout", h.logout)
}

// login checks the password and starts a session. The cheap checks come first, and a limited
// attempt costs neither a query nor a password check.
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		apierror.Write(w, r, notConfigured())
		return
	}
	if !h.originAllowed(r) {
		apierror.Write(w, r, originNotAllowed())
		return
	}
	ip := h.clients.Key(r)
	if decision := h.limiter.Allow(r.Context(), ratelimit.Check{Limit: loginIP, Key: ip}); !decision.OK {
		h.rateLimited(w, r, decision)
		return
	}
	credentials, apiErr := readCredentials(w, r)
	if apiErr != nil {
		apierror.Write(w, r, *apiErr)
		return
	}
	// Neither part has a space.
	account := ratelimit.Check{Limit: loginAccount, Key: ip + " " + credentials.email}
	if decision := h.limiter.Allow(r.Context(), account); !decision.OK {
		h.rateLimited(w, r, decision)
		return
	}

	admin, found, err := h.admin(r.Context(), credentials.email)
	if err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
		return
	}
	if !h.startCheck(r.Context()) {
		h.rateLimited(w, r, ratelimit.Decision{Limit: limitPasswordChecks, RetryAfter: time.Second})
		return
	}
	correct, err := h.check(r.Context(), credentials.password, admin, found)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "password check failed", "error", err)
		apierror.Write(w, r, apierror.New(http.StatusInternalServerError, apierror.CodeInternalError, false))
		return
	}
	if !correct {
		h.wrongCredentials(w, r)
		return
	}

	// Always a new one, never a value that the client sent (session fixation).
	sessionToken := token.New()
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	session, err := h.store.CreateAdminSession(ctx, admin.UserID, token.Hash(sessionToken), h.cfg.SessionTTL)
	if errors.Is(err, store.ErrAdminNotFound) {
		// Disabled during the password check.
		h.wrongCredentials(w, r)
		return
	}
	if err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
		return
	}
	h.logLogin(r.Context(), outcomeOK, slog.String("user_id", session.UserID.String()))
	http.SetCookie(w, sessionCookie(sessionToken, int(h.cfg.SessionTTL.Seconds())))
	apierror.WriteJSON(w, http.StatusOK, newSessionBody(session, csrfToken(sessionToken)))
}

// admin finds the user of the email; found is false without a usable one.
func (h *Handler) admin(ctx context.Context, email string) (admin store.AdminCredentials, found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	admin, err = h.store.AdminByEmail(ctx, email)
	if errors.Is(err, store.ErrAdminNotFound) {
		return store.AdminCredentials{}, false, nil
	}
	return admin, err == nil, err //nolint:wrapcheck // the store has wrapped it
}

// startCheck waits for a free password check. After true, the caller has to run check, which
// frees it.
func (h *Handler) startCheck(ctx context.Context) bool {
	wait := time.NewTimer(maxCheckWait)
	defer wait.Stop()
	select {
	case h.checks <- struct{}{}:
		return true
	case <-wait.C:
	case <-ctx.Done():
	}
	return false
}

// check runs exactly one password check, also without a user, so the time of the answer does not
// tell whether the user exists. No database connection is held during it.
func (h *Handler) check(ctx context.Context, given string, admin store.AdminCredentials, found bool) (bool, error) {
	defer func() { <-h.checks }()
	// Also with a user: the first call makes the hash, which must not single out an unknown one.
	encoded, err := password.Dummy()
	if err != nil {
		return false, err
	}
	if found {
		encoded = admin.PasswordHash
	}
	correct, err := password.Verify(given, encoded)
	if err != nil {
		// Only the stored hash can be malformed. The client learns nothing about it.
		h.logger.ErrorContext(ctx, "stored password hash is not usable",
			"user_id", admin.UserID.String(), "error", err)
		return false, nil
	}
	return correct && found, nil
}

// session returns the current session, so a reloaded admin UI goes on without a login.
func (h *Handler) session(w http.ResponseWriter, r *http.Request) {
	current, ok := currentFromContext(r.Context())
	if !ok {
		// Not reachable behind RequireSession.
		apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
		return
	}
	apierror.WriteJSON(w, http.StatusOK, newSessionBody(current.session, current.csrfToken))
}

// logout deletes the session and expires the cookie.
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	session, ok := SessionFromContext(r.Context())
	if !ok {
		// Not reachable behind RequireSession.
		apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	if err := h.store.DeleteAdminSession(ctx, session.ID); err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
		return
	}
	h.logger.InfoContext(r.Context(), "admin logout", "user_id", session.UserID.String())
	http.SetCookie(w, sessionCookie("", -1))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// wrongCredentials is the same answer for a wrong password, an unknown email and a disabled user.
func (h *Handler) wrongCredentials(w http.ResponseWriter, r *http.Request) {
	h.logLogin(r.Context(), outcomeWrongCredentials)
	apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
}

func (h *Handler) rateLimited(w http.ResponseWriter, r *http.Request, refused ratelimit.Decision) {
	h.logLogin(r.Context(), outcomeRateLimited, slog.String("limit", refused.Limit))
	apierror.Write(w, r, apierror.New(http.StatusTooManyRequests, apierror.CodeRateLimited, true).
		WithRetryAfter(refused.RetryAfterSeconds()))
}

// logLogin writes the one log line of a login attempt. It never gets the email, also not of a
// failed one: people type passwords into the email field.
func (h *Handler) logLogin(ctx context.Context, outcome string, attrs ...slog.Attr) {
	h.logger.LogAttrs(ctx, slog.LevelInfo, "admin login", append([]slog.Attr{slog.String("outcome", outcome)}, attrs...)...)
}

// notConfigured is the answer without the database settings. Retrying cannot help: somebody has
// to set them.
func notConfigured() apierror.Error {
	return apierror.New(http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable, false).
		With("dependency", dependencyPostgres)
}

// databaseError logs err and returns its answer. The errors of the store never hold the
// arguments of a query.
func (h *Handler) databaseError(ctx context.Context, err error) apierror.Error {
	h.logger.ErrorContext(ctx, "database error", "error", err)
	return apierror.New(http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable, true).
		With("dependency", dependencyPostgres)
}
