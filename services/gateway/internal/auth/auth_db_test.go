package auth_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// TestMiddlewareWithStore runs the middleware on the real store. It needs PostgreSQL with
// the gateway migrations (scripts/test-db.sh) and skips without GATEWAY_TEST_DATABASE_URL.
func TestMiddlewareWithStore(t *testing.T) {
	dsn := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	workspaceID := uuid.Must(uuid.NewV7())
	appID, err := db.CreateApplication(ctx, workspaceID, "auth-test", pii.ModeBlock, catalog.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	key, prefix, hash := apikey.Generate()
	keyID, err := db.CreateKey(ctx, appID, prefix, hash)
	if err != nil {
		t.Fatal(err)
	}
	unknown, _, _ := apikey.Generate()

	cases := map[string]struct {
		key        string
		wantStatus int
	}{
		"issued key": {key: key, wantStatus: http.StatusNoContent},
		"random key": {key: unknown, wantStatus: http.StatusUnauthorized},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var got store.Principal
			var called bool
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				got, _ = auth.FromContext(r.Context())
				w.WriteHeader(http.StatusNoContent)
			})
			h := requestid.Middleware(auth.Middleware(db, slog.New(slog.DiscardHandler))(next))
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/models", http.NoBody)
			req.Header.Set("Authorization", "Bearer "+tc.key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if wantCalled := tc.wantStatus == http.StatusNoContent; called != wantCalled {
				t.Errorf("next called = %v, want %v", called, wantCalled)
			}
			if called {
				want := store.Principal{
					KeyID: keyID, ApplicationID: appID, WorkspaceID: workspaceID, PIIMode: pii.ModeBlock,
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("principal = %+v, want %+v", got, want)
				}
			}
		})
	}
}
