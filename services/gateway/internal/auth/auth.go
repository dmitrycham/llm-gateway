// Package auth authenticates OpenAI clients on the public listener with application API
// keys (`Authorization: Bearer <key>`, gateway.yaml securityScheme apiKey).
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// LookupTimeout bounds the key lookup and, apart from it, the quota check (Quota). Public
// requests wait for them, so a stalled database must fail fast with 503 instead of holding
// the request (and shutdown) open.
const LookupTimeout = 2 * time.Second

// KeyLookup finds the principal of an active key by its hash. It returns
// store.ErrKeyNotFound when there is none.
type KeyLookup interface {
	LookupKey(ctx context.Context, keyHash []byte) (store.Principal, error)
}

type ctxKey struct{}

// FromContext returns the principal that Middleware stored, and whether there is one.
func FromContext(ctx context.Context) (store.Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(store.Principal)
	return p, ok
}

// Middleware lets a request through only with an active API key. A missing, malformed
// or unknown key gets 401; a failed lookup gets 503, because the key may be valid.
// requestid.Middleware must run first: the error body carries the request ID.
func Middleware(lookup KeyLookup, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				unauthenticated(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), LookupTimeout)
			p, err := lookup.LookupKey(ctx, apikey.Hash(key))
			cancel()
			switch {
			case errors.Is(err, store.ErrKeyNotFound):
				unauthenticated(w, r)
				return
			case err != nil:
				unavailable(w, r, logger, "api key lookup", err)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
		})
	}
}

// bearerToken returns the credentials of a Bearer header. The scheme is case-insensitive
// (RFC 9110 11.1).
func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

func unauthenticated(w http.ResponseWriter, r *http.Request) {
	// RFC 9110 15.5.2: a 401 carries a challenge for the expected scheme.
	w.Header().Set("WWW-Authenticate", "Bearer")
	apierror.Write(w, r, http.StatusUnauthorized, apierror.Error{
		Message: "API key is missing or invalid",
		Type:    apierror.TypeAuthentication,
		Code:    apierror.CodeUnauthenticated,
	})
}

// unavailable ends a request whose database call about the key failed with err; step names the
// call in the log. The reply is 503, because the key may be valid.
func unavailable(w http.ResponseWriter, r *http.Request, logger *slog.Logger, step string, err error) {
	// The gateway logger does not add request_id from the context yet (ADR-011).
	attrs := []any{"request_id", requestid.FromContext(r.Context()), "error", err}
	if r.Context().Err() != nil {
		// The client is gone, so nobody reads a reply; not a server error.
		logger.DebugContext(r.Context(), step+" cancelled", attrs...)
		return
	}
	logger.ErrorContext(r.Context(), step+" failed", attrs...)
	apierror.Write(w, r, http.StatusServiceUnavailable, apierror.Error{
		Message:   "Authentication is temporarily unavailable",
		Type:      apierror.TypeAPI,
		Code:      apierror.CodeDependencyUnavailable,
		Retryable: true,
	})
}

// ServiceTokenMiddleware lets a request through only when its Authorization header carries
// a Bearer token matching expected (gateway.yaml securityScheme serviceToken). Comparison
// is constant-time over SHA-256 digests so token length is not leaked either. An empty
// expected token fails closed (every request gets 401).
// requestid.Middleware must run first: the error body carries the request ID.
func ServiceTokenMiddleware(expected string) func(http.Handler) http.Handler {
	var wantHash [sha256.Size]byte
	configured := expected != ""
	if configured {
		wantHash = sha256.Sum256([]byte(expected))
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !configured {
				unauthenticatedServiceToken(w, r)
				return
			}
			got, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				unauthenticatedServiceToken(w, r)
				return
			}
			gotHash := sha256.Sum256([]byte(got))
			if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
				unauthenticatedServiceToken(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func unauthenticatedServiceToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	apierror.Write(w, r, http.StatusUnauthorized, apierror.Error{
		Message: "Service token is missing or invalid",
		Type:    apierror.TypeAuthentication,
		Code:    apierror.CodeUnauthenticated,
	})
}
