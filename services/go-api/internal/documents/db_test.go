package documents_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// dbUploads is the upload route on a real store, with an editor of the first of two workspaces.
type dbUploads struct {
	conn              *pgx.Conn
	ai                *uploader
	router            http.Handler
	workspace, second uuid.UUID
	userID            uuid.UUID
	csrf              string
	cookies           []*http.Cookie
}

// newDBUploads needs PostgreSQL with the app migrations (scripts/test-db.sh). The audit rows of
// its tests stay behind: they cannot be deleted.
func newDBUploads(t *testing.T) *dbUploads {
	t.Helper()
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

	return &dbUploads{
		conn: conn, ai: ai, router: router, workspace: workspace, second: second, userID: userID,
		csrf: session.CSRF, cookies: login.Result().Cookies(),
	}
}

// request is an upload with the session of the editor; an empty key sends none.
func (d *dbUploads) request(t *testing.T, workspace uuid.UUID, key string, parts ...part) *http.Request {
	t.Helper()
	body, contentType := form(t, parts...)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/workspaces/"+workspace.String()+"/documents", bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-CSRF-Token", d.csrf)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	for _, c := range d.cookies {
		req.AddCookie(c)
	}
	return req
}

func (d *dbUploads) serve(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	d.router.ServeHTTP(rec, req)
	return rec
}

func (d *dbUploads) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := d.conn.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFullUploadWithDatabase(t *testing.T) {
	d := newDBUploads(t)
	ctx, conn, ai := t.Context(), d.conn, d.ai
	workspace, second, userID := d.workspace, d.second, d.userID
	exec := func(ctx context.Context, sql string, args ...any) {
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Error(err)
		}
	}
	post := func(workspace uuid.UUID) (int, string, string) {
		rec := d.serve(d.request(t, workspace, "", file("file", "a.md", "content")))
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

const auditRows = `SELECT count(*) FROM app.audit_log WHERE workspace_id = $1 AND action = 'document.uploaded'`

func TestIdempotentUploadWithDatabase(t *testing.T) {
	d := newDBUploads(t)
	key := uuid.NewString()
	upload := func(key, title string) *httptest.ResponseRecorder {
		return d.serve(d.request(t, d.workspace, key, file("file", "a.md", "content"), value("title", title)))
	}
	first := upload(key, "TITLE-MARKER")
	if first.Code != http.StatusAccepted {
		t.Fatalf("upload: %d %s", first.Code, first.Body)
	}
	// The retry has the key in the other letter case.
	again := upload(strings.ToUpper(key), "TITLE-MARKER")
	if again.Code != http.StatusAccepted || again.Body.String() != first.Body.String() {
		t.Errorf("retry: %d %s, want %s", again.Code, again.Body, first.Body)
	}
	if other := upload(key, "Other"); other.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(other.Body.String(), `"code":"idempotency_key_reuse"`) {
		t.Errorf("another title: %d %s", other.Code, other.Body)
	}
	if len(d.ai.calls) != 1 {
		t.Errorf("%d calls of ai-service, want 1", len(d.ai.calls))
	}
	if n := d.count(t, auditRows, d.workspace); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
	if n := d.count(t, `SELECT count(*) FROM app.idempotency_keys WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("%d key rows, want 1", n)
	}
	for _, secret := range []string{key, strings.ReplaceAll(key, "-", ""), "TITLE-MARKER", "a.md"} {
		if n := d.count(t, `SELECT count(*) FROM app.idempotency_keys k
			WHERE workspace_id = $1 AND strpos(lower(k::text), lower($2)) > 0`, d.workspace, secret); n != 0 {
			t.Errorf("the table holds %q", secret)
		}
	}
}

func TestParallelUploadsWithDatabase(t *testing.T) {
	d := newDBUploads(t)
	key := uuid.NewString()
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	// Only the first call is held, so a second one fails the test instead of hanging it.
	d.ai.during = func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	requests := make([]*http.Request, 6)
	for i := range requests {
		requests[i] = d.request(t, d.workspace, key, file("file", "a.md", "content"))
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- d.serve(requests[0]) }()
	select {
	case <-entered:
	case rec := <-first:
		t.Fatalf("the first upload did not reach ai-service: %d %s", rec.Code, rec.Body)
	}

	var wg sync.WaitGroup
	for _, req := range requests[1:] {
		wg.Go(func() {
			rec := d.serve(req)
			wait, err := strconv.Atoi(rec.Header().Get("Retry-After"))
			if rec.Code != http.StatusConflict || err != nil || wait < 1 || wait > 5 ||
				!strings.Contains(rec.Body.String(), `"code":"request_in_progress"`) {
				t.Errorf("parallel upload: %d %s, Retry-After %d", rec.Code, rec.Body, wait)
			}
		})
	}
	wg.Wait()
	close(release)
	if rec := <-first; rec.Code != http.StatusAccepted {
		t.Errorf("first upload: %d %s", rec.Code, rec.Body)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d calls of ai-service, want 1", n)
	}
	if n := d.count(t, auditRows, d.workspace); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
}
