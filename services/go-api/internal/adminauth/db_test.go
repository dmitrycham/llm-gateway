package adminauth_test

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// TestFullRunWithDatabase needs PostgreSQL with the app migrations (scripts/test-db.sh).
func TestFullRunWithDatabase(t *testing.T) {
	dsn := os.Getenv("GO_API_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GO_API_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	workspace := uuid.New()
	email := "t-" + uuid.NewString() + "@example.org"
	t.Cleanup(func() {
		done := context.WithoutCancel(ctx)
		if _, err := conn.Exec(done, `DELETE FROM app.users WHERE email = $1`, email); err != nil {
			t.Error(err)
		}
		if _, err := conn.Exec(done, `DELETE FROM app.workspaces WHERE id = $1`, workspace); err != nil {
			t.Error(err)
		}
		_ = conn.Close(done)
	})
	if _, err := conn.Exec(ctx, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'auth-test')`, workspace); err != nil {
		t.Fatal(err)
	}
	given := password.Generate()
	hash, err := password.Hash(given)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := db.CreateAdmin(ctx, email, hash, workspace, store.RoleOwner)
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.DiscardHandler)
	router := server.NewRouter(logger, adminauth.New(db, adminauth.Config{SessionTTL: sessionTTL}, logger).Routes)

	login := serve(ctx, t, router, request{method: http.MethodPost, path: loginPath, body: loginBody(email, given)})
	c := login.cookie()
	if login.code != http.StatusOK || c == nil {
		t.Fatalf("login: %d %s", login.code, login.raw)
	}
	wantUser := map[string]any{"user_id": userID.String(), "email": email}
	wantWorkspaces := []any{map[string]any{"workspace_id": workspace.String(), "name": "auth-test", "role": "owner"}}
	if !reflect.DeepEqual(login.body["user"], wantUser) || !reflect.DeepEqual(login.body["workspaces"], wantWorkspaces) {
		t.Errorf("login body = %s", login.raw)
	}
	get := request{method: http.MethodGet, path: sessionPath, header: cookieHeader(c.Value)}
	current := serve(ctx, t, router, get)
	if current.code != http.StatusOK || !reflect.DeepEqual(current.body, login.body) {
		t.Errorf("session: %d %s, want %s", current.code, current.raw, login.raw)
	}
	csrf, _ := login.body["csrf_token"].(string)
	if out := serve(ctx, t, router, logoutRequest(c.Value, csrf)); out.code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", out.code, out.raw)
	}
	if after := serve(ctx, t, router, get); after.code != http.StatusUnauthorized {
		t.Errorf("after the logout: %d %s", after.code, after.raw)
	}
}
