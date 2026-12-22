package widget

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/token"
)

// createSession creates a guest session of a site and returns its token, once (FR-01).
func (h *Handler) createSession(w http.ResponseWriter, r *http.Request) {
	switch {
	case h.store == nil:
		apierror.Write(w, r, notConfigured(dependencyPostgres))
		return
	case h.ai == nil:
		apierror.Write(w, r, notConfigured(dependencyAIService))
		return
	}
	siteKey := chi.URLParam(r, "site_key")
	if !siteKeyPattern.MatchString(siteKey) {
		apierror.Write(w, r, invalidPath("site_key"))
		return
	}
	// Before the limits: random site keys would otherwise fill the limiter.
	siteID, err := h.siteID(r.Context(), siteKey)
	if err != nil {
		h.siteError(w, r, err)
		return
	}
	client := h.clients.Key(r) + " " + siteID.String()
	if decision := h.limiter.Allow(r.Context(),
		ratelimit.Check{Limit: h.limits.sessionMinute, Key: client},
		ratelimit.Check{Limit: h.limits.sessionDay, Key: client},
	); !decision.OK {
		h.rateLimited(w, r, decision)
		return
	}
	body, apiErr := jsonbody.Read(w, r, maxSessionBody, jsonbody.ValidationFailed(jsonbody.RootPath, "must have at most 8192 bytes"))
	if apiErr == nil {
		apiErr = checkSessionBody(body)
	}
	if apiErr != nil {
		apierror.Write(w, r, *apiErr)
		return
	}

	sessionToken := token.New()
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	session, err := h.store.CreateSession(ctx, siteKey, token.Hash(sessionToken), h.cfg.SessionTTL)
	if err != nil {
		h.siteError(w, r, err)
		return
	}
	apierror.WriteJSON(w, http.StatusCreated, sessionBody{
		SessionID:    session.ID,
		SessionToken: sessionToken,
		ExpiresAt:    session.ExpiresAt.UTC(),
		Limits: sessionLimits{
			MaxMessages:      session.MaxMessages,
			MaxMessageLength: maxMessageLength,
		},
	})
}

func (h *Handler) siteID(ctx context.Context, siteKey string) (uuid.UUID, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return h.store.SiteID(ctx, siteKey) //nolint:wrapcheck // the store has wrapped it
}

// siteError answers an error of the store for a site key.
func (h *Handler) siteError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrSiteNotFound) {
		apierror.Write(w, r, notFound())
		return
	}
	apierror.Write(w, r, h.databaseError(r.Context(), err))
}
