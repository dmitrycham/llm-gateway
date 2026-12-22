package adminauth

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/permission"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	workspaceParam = "workspace_id"
	// uuidLength is the length of the UUID form of public.yaml. The other forms that uuid.Parse
	// accepts all have another length.
	uuidLength = 36
)

type workspaceKey struct{}

// WorkspaceFromContext returns the workspace that RequireWorkspace has checked. Handlers use only
// this value, never the path.
func WorkspaceFromContext(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(workspaceKey{}).(uuid.UUID)
	return id, ok
}

// RequireWorkspace passes only members of the workspace in the path whose role has the permission.
// It is for routes with {workspace_id}, and has to run after RequireSession and, on a changing
// route, after RequireCSRF.
//
// RequireSession reads the memberships from the database for every request, so a removed member
// loses access at once. A workspace of somebody else, an unknown one and a deleted one give the
// same 404, which does not reveal whether it exists.
func (h *Handler) RequireWorkspace(p permission.Permission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			session, ok := SessionFromContext(r.Context())
			if !ok {
				// Not reachable behind RequireSession.
				apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
				return
			}
			given := chi.URLParam(r, workspaceParam)
			workspaceID, err := uuid.Parse(given)
			if err != nil || len(given) != uuidLength {
				apierror.Write(w, r, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).
					With("parameter", workspaceParam))
				return
			}
			role, ok := roleIn(session, workspaceID)
			if !ok {
				apierror.Write(w, r, apierror.New(http.StatusNotFound, apierror.CodeNotFound, false))
				return
			}
			if !permission.Allows(role, p) {
				apierror.Write(w, r, apierror.New(http.StatusForbidden, apierror.CodeForbidden, false))
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), workspaceKey{}, workspaceID)))
		})
	}
}

// roleIn returns the role of the session's user in the workspace; ok is false without a membership.
func roleIn(session store.AdminSession, workspaceID uuid.UUID) (role string, ok bool) {
	for _, m := range session.Memberships {
		if m.WorkspaceID == workspaceID {
			return m.Role, true
		}
	}
	return "", false
}
