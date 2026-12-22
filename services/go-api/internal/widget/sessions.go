package widget

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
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
	if errors.Is(err, store.ErrSiteNotFound) {
		apierror.Write(w, r, notFound())
		return
	}
	if err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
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
