package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// QuotaTaker takes one request from the quota of an active key. Zero means that the request
// may run, anything else is the wait before the next try. It returns store.ErrKeyNotFound when
// the key is not active any more.
type QuotaTaker interface {
	TakeKeyRequest(ctx context.Context, keyID uuid.UUID, defaultPerMinute int) (time.Duration, error)
}

// Quota lets a request through only within the request quota of its API key;
// defaultPerMinute applies to a key without a quota of its own. Above it, the reply is 429
// with Retry-After. It must run behind Middleware, which stores the principal.
//
// It runs before the body is read, so a request that turns out to be invalid counts too. When
// Idempotency-Key replay is built for the public route, its check must come before this one: a
// replay is not subject to quotas (gateway.yaml).
func Quota(taker QuotaTaker, defaultPerMinute int, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := FromContext(r.Context())
			if !ok {
				// Only a wiring bug gets here: the route must sit behind Middleware.
				logger.ErrorContext(r.Context(), "request quota without principal",
					"request_id", requestid.FromContext(r.Context()))
				unauthenticated(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), LookupTimeout)
			wait, err := taker.TakeKeyRequest(ctx, p.KeyID, defaultPerMinute)
			cancel()
			switch {
			case errors.Is(err, store.ErrKeyNotFound):
				// Revoked since the lookup.
				unauthenticated(w, r)
				return
			case err != nil:
				unavailable(w, r, logger, "api key quota check", err)
				return
			case wait > 0:
				logger.InfoContext(r.Context(), "request quota exceeded",
					"request_id", requestid.FromContext(r.Context()),
					"key_id", p.KeyID, "application_id", p.ApplicationID)
				w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds(wait), 10))
				apierror.Write(w, r, http.StatusTooManyRequests, apierror.Error{
					Message:   "The request quota of this API key is used up, retry later",
					Type:      apierror.TypeRateLimit,
					Code:      apierror.CodeRateLimited,
					Retryable: true,
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// retryAfterSeconds rounds a wait above zero up to whole seconds, so it is at least 1: a
// client that waits as told is not refused for coming a moment too early.
func retryAfterSeconds(wait time.Duration) int64 {
	return int64((wait + time.Second - 1) / time.Second)
}
