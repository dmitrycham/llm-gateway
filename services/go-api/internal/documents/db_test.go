package documents_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/documents"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// TestFullUploadWithDatabase needs PostgreSQL with the app migrations (scripts/test-db.sh). Its
// audit rows stay behind: they cannot be deleted.
func TestFullUploadWithDatabase(t *testing.T) {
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
	workspace, second := uuid.New(), uuid.New()
	email := "t-" + uuid.NewString() + "@example.org"
	exec := func(ctx context.Context, sql string, args ...any) {
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() {
		done := context.WithoutCancel(ctx)
		exec(done, `DELETE FROM app.users WHERE email = $1`, email)
		exec(done, `DELETE FROM app.workspaces WHERE id IN ($1, $2)`, workspace, second)
		_ = conn.Close(done)
	})
	exec(ctx, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'upload-test'), ($2, 'upload-other')`, workspace, second)
	given := password.Generate()
	hash, err := password.Hash(given)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := db.CreateAdmin(ctx, email, hash, workspace, store.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}

	ai := &uploader{result: aiservice.Uploaded{DocumentID: uuid.New(), VersionID: uuid.New(), JobID: uuid.New()}}
	logger := slog.New(slog.DiscardHandler)
	admin := adminauth.New(db, ratelimit.NewMemory(100, time.Now), clientip.New(nil), adminauth.Config{SessionTTL: time.Hour}, logger)
	uploads := documents.New(ai, db, documents.Config{MaxBytes: maxBytes, Deadline: time.Minute}, logger)
	router := server.NewRouter(logger, admin.Routes, uploads.Routes(admin))

	credentials, err := json.Marshal(map[string]string{"email": email, "password": given})
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	router.ServeHTTP(login, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/auth/login",
		bytes.NewReader(credentials)))
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || login.Code != http.StatusOK {
		t.Fatalf("login: %d %v", login.Code, err)
	}

	post := func(workspace uuid.UUID) (int, string, string) {
		body, contentType := form(t, file("file", "a.md", "content"))
		req := httptest.NewRequestWithContext(ctx, http.MethodPost,
			"/api/v1/workspaces/"+workspace.String()+"/documents", bytes.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-CSRF-Token", session.CSRF)
		for _, c := range login.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String(), rec.Header().Get("X-Request-ID")
	}
	code, body, requestID := post(workspace)
	if code != http.StatusAccepted {
		t.Fatalf("upload: %d %s", code, body)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM app.audit_log WHERE workspace_id = $1
		AND action = 'document.uploaded' AND target_type = 'document' AND target_id = $2 AND actor_user_id = $3
		AND request_id = $4`, workspace, ai.result.DocumentID, userID, requestID).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d audit rows, %v; want 1", n, err)
	}
	// The same user is not a member of the second workspace.
	if code, body, _ := post(second); code != http.StatusNotFound {
		t.Errorf("second workspace: %d %s", code, body)
	}
	exec(ctx, `UPDATE app.workspaces SET deleted_at = now() WHERE id = $1`, workspace)
	if code, body, _ := post(workspace); code != http.StatusNotFound {
		t.Errorf("deleted workspace: %d %s", code, body)
	}
}
