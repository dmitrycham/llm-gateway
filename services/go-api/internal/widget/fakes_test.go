package widget_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

// fakeQuestion is a user row and its answer.
type fakeQuestion struct {
	session     uuid.UUID
	key, body   []byte
	content     string
	q           store.Question
	lockedUntil time.Time
}

type createdSession struct {
	siteKey string
	hash    []byte
	ttl     time.Duration
}

// fakeStore keeps the widget tables in memory. The SQL behind the same rules is tested against
// PostgreSQL in package store.
type fakeStore struct {
	// open counts the calls that are running: a connection is held only during a call.
	open atomic.Int32

	mu        sync.Mutex
	sessions  map[string]store.Session // by token hash
	counts    map[uuid.UUID]int64
	max       int64
	questions []*fakeQuestion
	// fail makes the method with the name return the error.
	fail map[string]error
	// startState, when set, is what StartQuestion decides without looking at the questions.
	startState store.StartState
	created    []createdSession
	// origins is app.sites.allowed_origins by site key: a key without an entry is no site.
	origins map[string][]string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		sessions: map[string]store.Session{}, counts: map[uuid.UUID]int64{}, max: 50,
		fail: map[string]error{}, origins: map[string][]string{"demo": {}},
	}
}

func (s *fakeStore) enter(method string) (done func(), err error) {
	s.open.Add(1)
	s.mu.Lock()
	return func() {
		s.mu.Unlock()
		s.open.Add(-1)
	}, s.fail[method]
}

func (s *fakeStore) addSession(token string, expired bool) store.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := store.Session{ID: uuid.New(), WorkspaceID: uuid.New(), SiteID: uuid.New(), Expired: expired}
	hash := sha256.Sum256([]byte(token))
	s.sessions[string(hash[:])] = session
	return session
}

func (s *fakeStore) setOrigins(siteKey string, origins ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.origins[siteKey] = origins
}

func (s *fakeStore) AllowedOrigins(_ context.Context, siteKey string) ([]string, error) {
	done, err := s.enter("AllowedOrigins")
	defer done()
	if err != nil {
		return nil, err
	}
	origins, ok := s.origins[siteKey]
	if !ok {
		return nil, store.ErrSiteNotFound
	}
	return slices.Clone(origins), nil
}

// add stores a question as if an earlier request had left it.
func (s *fakeStore) add(q *fakeQuestion) *fakeQuestion {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts[q.session]++
	s.questions = append(s.questions, q)
	return q
}

func (s *fakeStore) snapshot() []fakeQuestion {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]fakeQuestion, len(s.questions))
	for i, q := range s.questions {
		out[i] = *q
	}
	return out
}

func (s *fakeStore) count(session uuid.UUID) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[session]
}

// siteID is the ID that the fake gives a site: the same for every call.
func siteID(siteKey string) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(siteKey))
}

func (s *fakeStore) SiteID(_ context.Context, siteKey string) (uuid.UUID, error) {
	done, err := s.enter("SiteID")
	defer done()
	if err != nil {
		return uuid.Nil, err
	}
	if _, ok := s.origins[siteKey]; !ok {
		return uuid.Nil, store.ErrSiteNotFound
	}
	return siteID(siteKey), nil
}

func (s *fakeStore) CreateSession(_ context.Context, siteKey string, hash []byte, ttl time.Duration,
) (store.NewSession, error) {
	done, err := s.enter("CreateSession")
	defer done()
	if err != nil {
		return store.NewSession{}, err
	}
	s.created = append(s.created, createdSession{siteKey, slices.Clone(hash), ttl})
	id := uuid.New()
	s.sessions[string(hash)] = store.Session{ID: id, WorkspaceID: uuid.New(), SiteID: uuid.New()}
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	return store.NewSession{ID: id, ExpiresAt: expires, MaxMessages: s.max}, nil
}

func (s *fakeStore) SessionByTokenHash(_ context.Context, hash []byte) (store.Session, error) {
	done, err := s.enter("SessionByTokenHash")
	defer done()
	if err != nil {
		return store.Session{}, err
	}
	session, ok := s.sessions[string(hash)]
	if !ok {
		return store.Session{}, store.ErrSessionNotFound
	}
	return session, nil
}

func (s *fakeStore) StartQuestion(_ context.Context, n store.NewQuestion) (store.Start, error) {
	done, err := s.enter("StartQuestion")
	defer done()
	if err != nil {
		return store.Start{}, err
	}
	if s.startState != 0 {
		return store.Start{State: s.startState}, nil
	}
	for _, f := range s.questions {
		if f.session != n.SessionID || !bytes.Equal(f.key, n.KeyHash) {
			continue
		}
		left := time.Until(f.lockedUntil)
		switch {
		case !bytes.Equal(f.body, n.RequestHash):
			return store.Start{State: store.StartKeyReused}, nil
		case f.q.Status == store.StatusCompleted:
			return store.Start{State: store.StartCompleted, Question: f.q}, nil
		case f.q.Status == store.StatusFailed && !f.q.Failure.Retryable:
			return store.Start{State: store.StartFailed, Question: f.q}, nil
		case f.q.Status == store.StatusAccepted && left > 0:
			return store.Start{State: store.StartInProgress, Question: f.q, LockLeft: left}, nil
		}
		f.q.Status, f.q.Failure, f.lockedUntil = store.StatusAccepted, nil, time.Now().Add(n.LockFor)
		return store.Start{State: store.StartRun, Question: f.q}, nil
	}
	if s.counts[n.SessionID] >= s.max {
		return store.Start{State: store.StartLimitReached}, nil
	}
	s.counts[n.SessionID]++
	f := &fakeQuestion{
		session: n.SessionID, key: n.KeyHash, body: n.RequestHash, content: n.Content,
		lockedUntil: time.Now().Add(n.LockFor),
		q: store.Question{
			ID: uuid.New(), Status: store.StatusAccepted, RequestID: n.RequestID,
			CreatedAt: time.Date(2026, 1, 1, 0, 0, len(s.questions), 0, time.UTC),
		},
	}
	s.questions = append(s.questions, f)
	return store.Start{State: store.StartRun, Question: f.q}, nil
}

func (s *fakeStore) HistoryBefore(_ context.Context, session, question uuid.UUID, limit int) ([]store.Turn, error) {
	done, err := s.enter("HistoryBefore")
	defer done()
	if err != nil {
		return nil, err
	}
	var turns []store.Turn
	for _, f := range s.questions {
		if f.q.ID == question {
			break
		}
		if f.session == session && f.q.Status == store.StatusCompleted {
			turns = append(turns, store.Turn{Role: store.RoleUser, Content: f.content},
				store.Turn{Role: store.RoleAssistant, Content: f.q.Answer.Content})
		}
	}
	return turns[max(len(turns)-limit, 0):], nil
}

func (s *fakeStore) find(id uuid.UUID) *fakeQuestion {
	for _, f := range s.questions {
		if f.q.ID == id {
			return f
		}
	}
	return nil
}

func (s *fakeStore) CompleteQuestion(ctx context.Context, a store.NewAnswer) (store.Question, error) {
	done, err := s.enter("CompleteQuestion")
	defer done()
	if err != nil {
		return store.Question{}, err
	}
	// The real store cannot write with a finished context either.
	if ctx.Err() != nil {
		return store.Question{}, ctx.Err()
	}
	f := s.find(a.QuestionID)
	if f == nil {
		return store.Question{}, store.ErrMessageNotFound
	}
	if f.q.Answer == nil {
		f.q.Answer = &a.Answer
	}
	f.q.Status, f.q.Failure, f.lockedUntil = store.StatusCompleted, nil, time.Time{}
	return f.q, nil
}

func (s *fakeStore) FailQuestion(ctx context.Context, id uuid.UUID, failure store.Failure) error {
	done, err := s.enter("FailQuestion")
	defer done()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if f := s.find(id); f != nil && f.q.Status == store.StatusAccepted {
		f.q.Status, f.q.Failure, f.lockedUntil = store.StatusFailed, &failure, time.Time{}
	}
	return nil
}

func (s *fakeStore) Question(_ context.Context, session, id uuid.UUID) (store.Question, error) {
	done, err := s.enter("Question")
	defer done()
	if err != nil {
		return store.Question{}, err
	}
	if f := s.find(id); f != nil && f.session == session {
		return f.q, nil
	}
	return store.Question{}, store.ErrMessageNotFound
}

func (s *fakeStore) Messages(_ context.Context, session uuid.UUID) ([]store.Message, error) {
	done, err := s.enter("Messages")
	defer done()
	if err != nil {
		return nil, err
	}
	var out []store.Message
	for _, f := range s.questions {
		if f.session != session {
			continue
		}
		out = append(out, store.Message{
			ID: f.q.ID, Role: store.RoleUser, Content: f.content, Status: f.q.Status,
			RequestID: f.q.RequestID, CreatedAt: f.q.CreatedAt, Failure: f.q.Failure,
		})
		if a := f.q.Answer; a != nil {
			out = append(out, store.Message{
				ID: uuid.New(), Role: store.RoleAssistant, Content: a.Content, Status: store.StatusCompleted,
				RequestID: a.RequestID, CreatedAt: f.q.CreatedAt, Grounding: a.Grounding, Sources: a.Sources,
			})
		}
	}
	return out, nil
}

// pipeListener is an in-memory net.Listener built on net.Pipe: no port is bound.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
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

type aiCall struct {
	method, path string
	header       http.Header
	body         map[string]any
}

// fakeAI speaks internal-ai.yaml on an in-memory listener.
type fakeAI struct {
	mu    sync.Mutex
	calls []aiCall
	// reply answers a call; nil gives a cited answer.
	reply http.HandlerFunc
}

const (
	documentID = "0193a1f0-0000-7000-8000-000000000001"
	versionID  = "0193a1f0-0000-7000-8000-000000000002"
	chunkID    = "0193a1f0-0000-7000-8000-000000000003"

	answerMarker = "ANSWER-MARKER"
	titleMarker  = "TITLE-MARKER"
)

const citedAnswer = `{"answer":"` + answerMarker + ` [S1]","grounding":"cited","citations":[{"label":"S1",` +
	`"document_id":"` + documentID + `","version_id":"` + versionID + `","chunk_id":"` + chunkID + `",` +
	`"title_at_generation":"` + titleMarker + `","section":null}],"provider":"mock","model":"mock-1","replayed":false}`

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (a *fakeAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	call := aiCall{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
	_ = json.NewDecoder(r.Body).Decode(&call.body)
	a.mu.Lock()
	a.calls = append(a.calls, call)
	reply := a.reply
	a.mu.Unlock()
	if reply == nil {
		writeJSON(w, http.StatusOK, citedAnswer)
		return
	}
	reply(w, r)
}

func (a *fakeAI) setReply(h http.HandlerFunc) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reply = h
}

func (a *fakeAI) requests() []aiCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

func startAI(t *testing.T, ai *fakeAI) *aiservice.Client {
	t.Helper()
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: ai, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	client, err := aiservice.New("http://ai-service:8000", "ai-token", 50*time.Millisecond,
		&http.Client{Transport: &http.Transport{DialContext: ln.dial, DisableKeepAlives: true}})
	if err != nil {
		t.Fatal(err)
	}
	return client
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

var defaultConfig = widget.Config{
	MessageDeadline: time.Minute, SessionTTL: 24 * time.Hour, HistoryMaxMessages: 6,
	SessionsPerMinute: 5, SessionsPerDay: 30, MessagesPerMinute: 10, MessagesPerHour: 60,
}

const testToken = "TOKEN-MARKER-0123456789"

// fakeLimiter records the checks of every call and allows, unless a limit is in refuse.
type fakeLimiter struct {
	mu    sync.Mutex
	calls [][]ratelimit.Check
	// refuse is the wait of each limit name that refuses.
	refuse map[string]time.Duration
}

func (l *fakeLimiter) Allow(_ context.Context, checks ...ratelimit.Check) ratelimit.Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, slices.Clone(checks))
	for _, c := range checks {
		if after, ok := l.refuse[c.Limit.Name]; ok {
			return ratelimit.Decision{Limit: c.Limit.Name, RetryAfter: after}
		}
	}
	return ratelimit.Decision{OK: true}
}

func (l *fakeLimiter) recorded() [][]ratelimit.Check {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// newWidget is widget.New with a limiter that allows everything and no trusted proxy.
func newWidget(db widget.Store, ai widget.Answerer, cfg widget.Config, logger *slog.Logger) *widget.Handler {
	return widget.New(db, ai, &fakeLimiter{}, clientip.New(nil), cfg, logger)
}

type harness struct {
	t       *testing.T
	store   *fakeStore
	ai      *fakeAI
	limiter *fakeLimiter
	logs    *syncBuffer
	handler http.Handler
	session store.Session
}

func newHarness(t *testing.T, cfg widget.Config) *harness {
	t.Helper()
	h := &harness{t: t, store: newFakeStore(), ai: &fakeAI{}, limiter: &fakeLimiter{}, logs: &syncBuffer{}}
	logger := logging.New(h.logs, slog.LevelDebug)
	h.handler = server.NewRouter(logger,
		widget.New(h.store, startAI(t, h.ai), h.limiter, clientip.New(nil), cfg, logger).Routes)
	h.session = h.store.addSession(testToken, false)
	return h
}

func (h *harness) messagesPath() string {
	return "/api/v1/sessions/" + h.session.ID.String() + "/messages"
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

func do(ctx context.Context, t *testing.T, handler http.Handler, method, path string, header http.Header, body string,
) reply {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	for name, values := range header {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	out := reply{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if err := json.Unmarshal(rec.Body.Bytes(), &out.body); err != nil {
		t.Errorf("%s %s: body %q is not JSON: %v", method, path, out.raw, err)
	}
	return out
}

func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

func (h *harness) get(path string) reply {
	h.t.Helper()
	return do(h.t.Context(), h.t, h.handler, http.MethodGet, path, bearer(testToken), "")
}

func askHeader(key string) http.Header {
	header := bearer(testToken)
	header.Set("Idempotency-Key", key)
	return header
}

func messageBody(message string) string {
	b, _ := json.Marshal(map[string]string{"message": message})
	return string(b)
}

func (h *harness) ask(key, message string) reply {
	h.t.Helper()
	return do(h.t.Context(), h.t, h.handler, http.MethodPost, h.messagesPath(), askHeader(key), messageBody(message))
}
