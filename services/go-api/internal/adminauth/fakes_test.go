package adminauth_test

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	testEmail    = "email-marker@example.org"
	testPassword = "PASSWORD-MARKER-123"
	sessionTTL   = 8 * time.Hour
	adminOrigin  = "https://admin.example.org"

	loginPath   = "/api/v1/auth/login"
	sessionPath = "/api/v1/auth/session"
	logoutPath  = "/api/v1/auth/logout"
)

var fixedExpiry = time.Date(2030, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))

// cheapHash is a stored hash with 1 iteration, so that a test does not pay for a real one.
func cheapHash(t *testing.T, given string) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	key, err := pbkdf2.Key(sha256.New, given, salt, 1, 32)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("pbkdf2-sha256$1$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

type fakeUser struct {
	id          uuid.UUID
	hash        string
	disabled    bool
	memberships []store.Membership
}

// fakeStore keeps the admin tables in memory. The SQL behind the same rules is tested against
// PostgreSQL in package store.
type fakeStore struct {
	mu       sync.Mutex
	users    map[string]*fakeUser          // by email
	sessions map[string]store.AdminSession // by token hash
	// calls are the names of the methods called.
	calls []string
	// fail makes the method with the name return the error.
	fail map[string]error
	// beforeCreate runs at the start of CreateAdminSession: what happens during the check.
	beforeCreate func()
	// beforeDelete runs, under the lock, before DeleteAdminSession looks for the session.
	beforeDelete func()
	createdTTL   time.Duration
}

func (s *fakeStore) enter(method string) error {
	s.calls = append(s.calls, method)
	return s.fail[method]
}

func (s *fakeStore) AdminByEmail(_ context.Context, email string) (store.AdminCredentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter("AdminByEmail"); err != nil {
		return store.AdminCredentials{}, err
	}
	u, ok := s.users[email]
	if !ok || u.disabled {
		return store.AdminCredentials{}, store.ErrAdminNotFound
	}
	return store.AdminCredentials{UserID: u.id, PasswordHash: u.hash}, nil
}

func (s *fakeStore) CreateAdminSession(_ context.Context, userID uuid.UUID, tokenHash []byte, ttl time.Duration,
) (store.AdminSession, error) {
	if s.beforeCreate != nil {
		s.beforeCreate()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter("CreateAdminSession"); err != nil {
		return store.AdminSession{}, err
	}
	for email, u := range s.users {
		if u.id != userID || u.disabled {
			continue
		}
		session := store.AdminSession{
			ID: uuid.New(), UserID: userID, Email: email, ExpiresAt: fixedExpiry,
			Memberships: slices.Clone(u.memberships),
		}
		s.sessions[string(tokenHash)] = session
		s.createdTTL = ttl
		return session, nil
	}
	return store.AdminSession{}, store.ErrAdminNotFound
}

func (s *fakeStore) AdminSessionByTokenHash(_ context.Context, tokenHash []byte) (store.AdminSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter("AdminSessionByTokenHash"); err != nil {
		return store.AdminSession{}, err
	}
	session, ok := s.sessions[string(tokenHash)]
	if !ok {
		return store.AdminSession{}, store.ErrAdminSessionNotFound
	}
	return session, nil
}

func (s *fakeStore) DeleteAdminSession(_ context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter("DeleteAdminSession"); err != nil {
		return err
	}
	if s.beforeDelete != nil {
		s.beforeDelete()
	}
	for hash, session := range s.sessions {
		if session.ID == id {
			delete(s.sessions, hash)
		}
	}
	return nil
}

func (s *fakeStore) called(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (s *fakeStore) sessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p) //nolint:wrapcheck // bytes.Buffer.Write never fails
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fullLimiter is the memory limiter with the full capacity, as Redis gives it: Memory alone gives half.
type fullLimiter struct{ *ratelimit.Memory }

func newFullLimiter() fullLimiter { return fullLimiter{ratelimit.NewMemory(1000, time.Now)} }

func (l fullLimiter) Allow(ctx context.Context, checks ...ratelimit.Check) ratelimit.Decision {
	doubled := slices.Clone(checks)
	for i := range doubled {
		doubled[i].Limit.Capacity *= 2
	}
	return l.Memory.Allow(ctx, doubled...)
}

// newAdmin is adminauth.New with its own limiter and no trusted proxy.
func newAdmin(db adminauth.Store, cfg adminauth.Config, logger *slog.Logger) *adminauth.Handler {
	return adminauth.New(db, newFullLimiter(), clientip.New(nil), cfg, logger)
}

type harness struct {
	t       *testing.T
	store   *fakeStore
	user    *fakeUser
	logs    *syncBuffer
	admin   *adminauth.Handler
	handler http.Handler
}

func newHarness(t *testing.T, uiOrigin string) *harness {
	t.Helper()
	user := &fakeUser{id: uuid.New(), hash: cheapHash(t, testPassword)}
	h := &harness{
		t: t, user: user, logs: &syncBuffer{},
		store: &fakeStore{
			users:    map[string]*fakeUser{testEmail: user},
			sessions: map[string]store.AdminSession{},
			fail:     map[string]error{},
		},
	}
	logger := logging.New(h.logs, slog.LevelDebug)
	h.admin = newAdmin(h.store, adminauth.Config{SessionTTL: sessionTTL, AdminUIOrigin: uiOrigin}, logger)
	h.handler = server.NewRouter(logger, h.admin.Routes)
	return h
}

// request is a request of one client; the zero header and address are those of httptest.
type request struct {
	method, path string
	header       http.Header
	remoteAddr   string
	body         string
}

type reply struct {
	code   int
	header http.Header
	raw    string
	body   map[string]any
}

func (r reply) errorObject() map[string]any {
	e, _ := r.body["error"].(map[string]any)
	return e
}

func (r reply) errorCode() string {
	code, _ := r.errorObject()["code"].(string)
	return code
}

func (r reply) details() map[string]any {
	d, _ := r.errorObject()["details"].(map[string]any)
	return d
}

// cookie returns the session cookie that the response sets, or nil.
func (r reply) cookie() *http.Cookie {
	for _, c := range (&http.Response{Header: r.header}).Cookies() {
		if c.Name == "admin_session" {
			return c
		}
	}
	return nil
}

func serve(ctx context.Context, t *testing.T, handler http.Handler, in request) reply {
	t.Helper()
	var body io.Reader = http.NoBody
	if in.body != "" {
		body = strings.NewReader(in.body)
	}
	req := httptest.NewRequestWithContext(ctx, in.method, in.path, body)
	for name, values := range in.header {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	if in.remoteAddr != "" {
		req.RemoteAddr = in.remoteAddr
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	out := reply{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if out.raw != "" {
		if err := json.Unmarshal(rec.Body.Bytes(), &out.body); err != nil {
			t.Errorf("%s %s: body %q is not JSON: %v", in.method, in.path, out.raw, err)
		}
	}
	return out
}

func (h *harness) serve(in request) reply {
	h.t.Helper()
	return serve(h.t.Context(), h.t, h.handler, in)
}

func loginBody(email, given string) string {
	b, _ := json.Marshal(map[string]string{"email": email, "password": given})
	return string(b)
}

func (h *harness) login(email, given string) reply {
	h.t.Helper()
	return h.serve(request{method: http.MethodPost, path: loginPath, body: loginBody(email, given)})
}

// mustLogin logs the test user in and returns the cookie value and the CSRF token.
func (h *harness) mustLogin() (cookie, csrf string) {
	h.t.Helper()
	rep := h.login(testEmail, testPassword)
	c := rep.cookie()
	if rep.code != http.StatusOK || c == nil {
		h.t.Fatalf("login: %d %s", rep.code, rep.raw)
	}
	csrf, _ = rep.body["csrf_token"].(string)
	return c.Value, csrf
}

func cookieHeader(value string) http.Header {
	return http.Header{"Cookie": {"admin_session=" + value}}
}

func logoutRequest(cookie string, csrf ...string) request {
	header := cookieHeader(cookie)
	if len(csrf) > 0 {
		header["X-Csrf-Token"] = csrf
	}
	return request{method: http.MethodPost, path: logoutPath, header: header}
}

func (h *harness) getSession(cookie string) reply {
	h.t.Helper()
	return h.serve(request{method: http.MethodGet, path: sessionPath, header: cookieHeader(cookie)})
}
