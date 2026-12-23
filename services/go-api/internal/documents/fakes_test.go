package documents_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/documents"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	cookie    = "session-token"
	userEmail = "email-marker@example.org"
	maxBytes  = 3 << 20
)

// sessions is the admin store: it knows one live session. The other methods are never reached.
type sessions struct {
	adminauth.Store
	session store.AdminSession
}

func (s sessions) AdminSessionByTokenHash(context.Context, []byte) (store.AdminSession, error) {
	return s.session, nil
}

// uploader records each call of ai-service.
type uploader struct {
	mu       sync.Mutex
	calls    []aiservice.UploadRequest
	files    []string
	deadline time.Time
	ctxErr   error
	err      error
	result   aiservice.Uploaded
	// during runs inside the call.
	during func()
}

func (u *uploader) Upload(ctx context.Context, r aiservice.UploadRequest) (aiservice.Uploaded, error) {
	if u.during != nil {
		u.during()
	}
	content, err := io.ReadAll(r.File)
	if err != nil {
		return aiservice.Uploaded{}, err //nolint:wrapcheck // a test
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, r)
	u.files = append(u.files, string(content))
	u.deadline, _ = ctx.Deadline()
	u.ctxErr = ctx.Err()
	if u.err != nil {
		return aiservice.Uploaded{}, u.err
	}
	return u.result, nil
}

type auditLog struct {
	keyStore
	events []store.AuditEvent
	err    error
	ctxErr error
	// timeout is the time that the write had left.
	timeout time.Duration
}

func (a *auditLog) WriteAudit(ctx context.Context, e store.AuditEvent) error {
	a.ctxErr = ctx.Err()
	if deadline, ok := ctx.Deadline(); ok {
		a.timeout = time.Until(deadline)
	}
	if a.err != nil {
		return a.err
	}
	a.events = append(a.events, e)
	return nil
}

// completion is one call of CompleteKey.
type completion struct {
	run      store.KeyRun
	response store.StoredResponse
	event    store.AuditEvent
}

// failure is one call of FailKey.
type failure struct {
	run   store.KeyRun
	final *store.StoredResponse
}

// storeCall is one call of a method for keys, with the state of its context.
type storeCall struct {
	name   string
	ctxErr error
	// timeout is the time that the call had left, 0 without a deadline.
	timeout time.Duration
}

// keyStore is the part of the fake store for idempotency keys. It does not keep state: a test says
// what a claim returns, and it records what the handler asks for.
type keyStore struct {
	// claim is what ClaimKey returns. The zero value gives the key to the caller.
	claim                                    store.Claim
	claimErr, completeErr, failErr, sweepErr error

	calls     []storeCall
	claims    []store.NewClaim
	runs      []store.KeyRun
	completed []completion
	failed    []failure
}

func (k *keyStore) note(ctx context.Context, name string) {
	call := storeCall{name: name, ctxErr: ctx.Err()}
	if deadline, ok := ctx.Deadline(); ok {
		call.timeout = time.Until(deadline)
	}
	k.calls = append(k.calls, call)
}

// names are the methods for keys that were called, in order.
func (k *keyStore) names() []string {
	var names []string
	for _, c := range k.calls {
		names = append(names, c.name)
	}
	return names
}

func (k *keyStore) ClaimKey(ctx context.Context, c store.NewClaim) (store.Claim, error) {
	k.note(ctx, "claim")
	k.claims = append(k.claims, c)
	if k.claimErr != nil {
		return store.Claim{}, k.claimErr
	}
	if k.claim.State != 0 {
		return k.claim, nil
	}
	run := store.KeyRun{WorkspaceID: c.WorkspaceID, KeyHash: c.KeyHash, LeaseToken: uuid.New()}
	k.runs = append(k.runs, run)
	return store.Claim{State: store.ClaimRun, Run: run}, nil
}

func (k *keyStore) CompleteKey(ctx context.Context, run store.KeyRun, response store.StoredResponse,
	e store.AuditEvent,
) error {
	k.note(ctx, "complete")
	k.completed = append(k.completed, completion{run, response, e})
	return k.completeErr
}

func (k *keyStore) FailKey(ctx context.Context, run store.KeyRun, final *store.StoredResponse) error {
	k.note(ctx, "fail")
	k.failed = append(k.failed, failure{run, final})
	return k.failErr
}

func (k *keyStore) DeleteExpiredKeys(ctx context.Context) error {
	k.note(ctx, "sweep")
	return k.sweepErr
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

type harness struct {
	t         *testing.T
	user      uuid.UUID
	workspace uuid.UUID
	ai        *uploader
	audit     *auditLog
	logs      *syncBuffer
	logger    *slog.Logger
	handler   http.Handler
	csrf      string
}

type options struct {
	role     string
	deadline time.Duration
	// ai replaces the fake; noAI configures none.
	ai   documents.Uploader
	noAI bool
}

// newHarness serves the routes with the handler of production, with every wrapper of the
// ResponseWriter.
func newHarness(t *testing.T, o options) *harness {
	t.Helper()
	if o.role == "" {
		o.role = store.RoleOwner
	}
	if o.deadline == 0 {
		o.deadline = time.Minute
	}
	h := &harness{
		t: t, user: uuid.New(), workspace: uuid.New(),
		ai: &uploader{result: aiservice.Uploaded{
			DocumentID: uuid.New(), VersionID: uuid.New(), JobID: uuid.New(),
		}},
		audit: &auditLog{}, logs: &syncBuffer{},
	}
	admins := sessions{session: store.AdminSession{
		ID: uuid.New(), UserID: h.user, Email: userEmail, ExpiresAt: time.Now().Add(time.Hour),
		Memberships: []store.Membership{{WorkspaceID: h.workspace, Name: "w", Role: o.role}},
	}}
	h.logger = logging.New(h.logs, slog.LevelDebug)
	admin := adminauth.New(admins, ratelimit.NewMemory(100, time.Now), clientip.New(nil), adminauth.Config{SessionTTL: time.Hour}, h.logger)
	ai := o.ai
	if ai == nil && !o.noAI {
		ai = h.ai
	}
	uploads := documents.New(ai, h.audit, documents.Config{MaxBytes: maxBytes, Deadline: o.deadline}, h.logger)
	h.handler = server.NewHandler(h.logger, metrics.New(), admin.Routes, uploads.Routes(admin))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/auth/session", http.NoBody)
	req.Header.Set("Cookie", "admin_session="+cookie)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	var body struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CSRF == "" {
		t.Fatalf("session: %d %s", rec.Code, rec.Body)
	}
	h.csrf = body.CSRF
	return h
}

// part is one part of a form; a nil filename makes a plain value.
type part struct {
	name     string
	filename *string
	content  string
}

func value(name, v string) part { return part{name: name, content: v} }

func file(name, filename, content string) part {
	return part{name: name, filename: &filename, content: content}
}

func form(t *testing.T, parts ...part) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
	for _, p := range parts {
		disposition := `form-data; name="` + quote(p.name) + `"`
		if p.filename != nil {
			disposition += `; filename="` + quote(*p.filename) + `"`
		}
		out, err := w.CreatePart(textproto.MIMEHeader{"Content-Disposition": {disposition}})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(out, p.content)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), w.FormDataContentType()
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

// fieldPaths are the paths of details.fields.
func (r reply) fieldPaths() []string {
	list, _ := r.details()["fields"].([]any)
	var paths []string
	for _, item := range list {
		m, _ := item.(map[string]any)
		path, _ := m["path"].(string)
		paths = append(paths, path)
	}
	return paths
}

// request is an upload with the session and the CSRF token.
func (h *harness) request(ctx context.Context, body io.Reader, contentType string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost,
		"/api/v1/workspaces/"+h.workspace.String()+"/documents", body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Cookie", "admin_session="+cookie)
	req.Header.Set("X-CSRF-Token", h.csrf)
	return req
}

func (h *harness) serve(req *http.Request) reply {
	h.t.Helper()
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	out := reply{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if err := json.Unmarshal(rec.Body.Bytes(), &out.body); err != nil {
		h.t.Errorf("body %q is not JSON: %v", out.raw, err)
	}
	return out
}

func (h *harness) post(parts ...part) reply {
	h.t.Helper()
	body, contentType := form(h.t, parts...)
	return h.serve(h.request(h.t.Context(), bytes.NewReader(body), contentType))
}

// uploadLines are the log records of the upload handler.
func (h *harness) uploadLines() []map[string]any {
	h.t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			h.t.Fatalf("log line %q: %v", line, err)
		}
		if record["msg"] == "document upload" {
			lines = append(lines, record)
		}
	}
	return lines
}

// pipeListener is an in-memory net.Listener built on net.Pipe: no port is bound.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	srv, client := net.Pipe()
	select {
	case l.conns <- srv:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
	}
	_ = srv.Close()
	_ = client.Close()
	return nil, errors.New("connection refused")
}

// aiClient is the real client of a fake ai-service.
func aiClient(t *testing.T, handler http.HandlerFunc) *aiservice.Client {
	t.Helper()
	ln := newPipeListener()
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	client, err := aiservice.New("http://ai-service", "TOKEN-MARKER", 0,
		&http.Client{Transport: &http.Transport{DialContext: ln.dial, DisableKeepAlives: true}})
	if err != nil {
		t.Fatal(err)
	}
	return client
}
