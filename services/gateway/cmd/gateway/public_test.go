package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// fakeKeys knows one key hash; err fails every lookup. Each lookup takes delay.
type fakeKeys struct {
	hash  []byte
	err   error
	delay time.Duration
}

func (f fakeKeys) LookupKey(_ context.Context, keyHash []byte) (store.Principal, error) {
	if f.delay > 0 {
		<-time.After(f.delay)
	}
	if f.err != nil {
		return store.Principal{}, f.err
	}
	if !bytes.Equal(keyHash, f.hash) {
		return store.Principal{}, store.ErrKeyNotFound
	}
	return store.Principal{
		KeyID: uuid.Must(uuid.NewV7()), ApplicationID: uuid.Must(uuid.NewV7()), WorkspaceID: uuid.Must(uuid.NewV7()),
	}, nil
}

// chatStub stands in for the chat handler and records what reached it.
type chatStub struct {
	called    bool
	principal bool
	requestID string
}

func (c *chatStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.called = true
	_, c.principal = auth.FromContext(r.Context())
	c.requestID = requestid.FromContext(r.Context())
	w.WriteHeader(http.StatusTeapot)
}

func TestPublicHandler(t *testing.T) {
	key, _, hash := apikey.Generate()
	const callerID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const chatPath = "/v1/chat/completions"
	cases := map[string]struct {
		keys          fakeKeys
		method, path  string
		authorization string
		requestID     string
		wantStatus    int
		wantCode      string // "" for a non-JSON body
		wantChat      bool
	}{
		"no key": {
			keys: fakeKeys{hash: hash}, wantStatus: http.StatusUnauthorized, wantCode: "unauthenticated",
		},
		"unknown key": {
			keys: fakeKeys{hash: hash}, authorization: "Bearer lgw_unknown", wantStatus: http.StatusUnauthorized,
			wantCode: "unauthenticated",
		},
		"valid key reaches the chat handler": {
			keys: fakeKeys{hash: hash}, authorization: "Bearer " + key, wantStatus: http.StatusTeapot, wantChat: true,
		},
		"valid key keeps the caller's request ID": {
			keys: fakeKeys{hash: hash}, authorization: "Bearer " + key, requestID: callerID,
			wantStatus: http.StatusTeapot, wantChat: true,
		},
		"no key on another path": {
			keys: fakeKeys{hash: hash}, method: http.MethodGet, path: "/v1/models",
			wantStatus: http.StatusUnauthorized, wantCode: "unauthenticated",
		},
		"valid key, other path": {
			keys: fakeKeys{hash: hash}, method: http.MethodGet, path: "/v1/models", authorization: "Bearer " + key,
			wantStatus: http.StatusNotFound,
		},
		"valid key, chat path with GET": {
			keys: fakeKeys{hash: hash}, method: http.MethodGet, authorization: "Bearer " + key,
			wantStatus: http.StatusMethodNotAllowed,
		},
		"lookup fails": {
			keys: fakeKeys{err: errors.New("db down")}, authorization: "Bearer " + key,
			wantStatus: http.StatusServiceUnavailable, wantCode: "dependency_unavailable",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			chat := &chatStub{}
			h := publicHandler(tc.keys, chat, metrics.New(), slog.New(slog.DiscardHandler))
			method, path := tc.method, tc.path
			if method == "" {
				method = http.MethodPost
			}
			if path == "" {
				path = chatPath
			}
			req := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			if tc.requestID != "" {
				req.Header.Set(requestid.Header, tc.requestID)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			rid := rec.Header().Get(requestid.Header)
			if !requestid.Valid(rid) {
				t.Errorf("X-Request-ID = %q, want a valid ID", rid)
			}
			if tc.requestID != "" && rid != tc.requestID {
				t.Errorf("X-Request-ID = %q, want the caller's %q", rid, tc.requestID)
			}
			if chat.called != tc.wantChat {
				t.Errorf("chat handler called = %v, want %v", chat.called, tc.wantChat)
			}
			if tc.wantChat && (!chat.principal || chat.requestID != rid) {
				t.Errorf("chat handler saw principal %v, request ID %q; want a principal and %q",
					chat.principal, chat.requestID, rid)
			}
			if tc.wantCode == "" {
				return
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
			}
			if body.Error.Code != tc.wantCode {
				t.Errorf("error.code = %q, want %q", body.Error.Code, tc.wantCode)
			}
			if body.RequestID != rid {
				t.Errorf("request_id = %q, want the header %q", body.RequestID, rid)
			}
		})
	}
}

func TestPublicHandlerRejectsInternalPaths(t *testing.T) {
	key, _, hash := apikey.Generate()
	const serviceToken = "svc-token-secret"
	paths := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/internal/v1/embeddings"},
		{http.MethodPost, "/internal/v1/chat/completions"},
		{http.MethodGet, "/internal/health/live"},
		{http.MethodGet, "/internal/health/ready"},
		{http.MethodGet, "/internal"},
	}
	authCases := map[string]string{
		"no key":        "",
		"service token": "Bearer " + serviceToken,
		"valid api key": "Bearer " + key,
	}
	for _, p := range paths {
		for authName, authHeader := range authCases {
			t.Run(p.path+" "+authName, func(t *testing.T) {
				chat := &chatStub{}
				h := publicHandler(fakeKeys{hash: hash}, chat, metrics.New(), slog.New(slog.DiscardHandler))
				req := httptest.NewRequestWithContext(t.Context(), p.method, p.path, http.NoBody)
				if authHeader != "" {
					req.Header.Set("Authorization", authHeader)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				if rec.Code != http.StatusNotFound {
					t.Errorf("status = %d, want 404; body %s", rec.Code, rec.Body.String())
				}
				if chat.called {
					t.Error("chat handler was called for /internal path")
				}
			})
		}
	}
}

// nopUsage accepts every usage row and audit event.
type nopUsage struct{}

var _ chatapi.AttemptRecorder = nopUsage{}

func (nopUsage) RecordAttempt(context.Context, store.UsageEvent, store.AuditEvent) error { return nil }

func (nopUsage) InsertAuditEvent(context.Context, store.AuditEvent) error { return nil }

// publicHandler starts the client's budget before the key lookup (chatapi.Arrival runs
// outside auth), so a slow lookup uses it up. The fake clock makes the timing exact.
func TestPublicHandlerBudgetCoversLookup(t *testing.T) {
	cases := map[string]struct {
		budgetMs   int
		wantStatus int
	}{
		"lookup longer than the budget": {budgetMs: 100, wantStatus: http.StatusGatewayTimeout},
		"lookup within the budget":      {budgetMs: 200, wantStatus: http.StatusOK},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cat, err := catalog.Load(catalog.ProviderMock, "")
				if err != nil {
					t.Fatal(err)
				}
				reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{catalog.ProviderMock: mock.New(0)})
				if err != nil {
					t.Fatal(err)
				}
				logger := slog.New(slog.DiscardHandler)
				key, _, hash := apikey.Generate()
				m := metrics.New()
				h := publicHandler(fakeKeys{hash: hash, delay: 150 * time.Millisecond},
					chatapi.New(routing.New(cat, reg, config.DefaultRoutingThresholdChars),
						nopUsage{}, m, 10*time.Second, logger), m, logger)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
					strings.NewReader(`{"model":"default-chat","messages":[{"role":"user","content":"hi"}]}`))
				req.Header.Set("Authorization", "Bearer "+key)
				req.Header.Set(chatapi.DeadlineHeader, strconv.Itoa(tc.budgetMs))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
				}
				if tc.wantStatus == http.StatusOK {
					return
				}
				var body struct {
					Error struct {
						Code      string `json:"code"`
						Retryable bool   `json:"retryable"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
				}
				if body.Error.Code != "timeout" || !body.Error.Retryable {
					t.Errorf("error = %+v, want a retryable timeout", body.Error)
				}
			})
		})
	}
}

// pipeListener is an in-memory net.Listener: each dial is one net.Pipe, so a real
// http.Server can be tested without binding a port.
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

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// usageCh hands the usage row of every attempt to the test. A blocked request has no
// usage row, so it never reaches the channel.
type usageCh chan store.UsageEvent

var _ chatapi.AttemptRecorder = usageCh(nil)

func (u usageCh) RecordAttempt(_ context.Context, e store.UsageEvent, _ store.AuditEvent) error {
	u <- e
	return nil
}

func (u usageCh) InsertAuditEvent(context.Context, store.AuditEvent) error { return nil }

// A stream outlives the server's ReadTimeout: once the body is read, net/http clears
// the read deadline (startBackgroundRead), so the request context is not cancelled
// mid-stream. The production chain (publicHandler, newServer) also has to pass every
// flush through.
func TestPublicServerStreamOutlivesReadTimeout(t *testing.T) {
	const (
		readTimeout = 200 * time.Millisecond
		chunkDelay  = 100 * time.Millisecond // four chunks: twice the read timeout
	)
	cat, err := catalog.Load(catalog.ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{catalog.ProviderMock: mock.New(chunkDelay)})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	key, _, hash := apikey.Generate()
	usage := make(usageCh, 1)
	m := metrics.New()
	srv := newServer(publicHandler(fakeKeys{hash: hash},
		chatapi.New(routing.New(cat, reg, config.DefaultRoutingThresholdChars), usage, m, 10*time.Second, logger),
		m, logger), logger)
	srv.ReadTimeout = readTimeout
	ln := newPipeListener()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	tr := &http.Transport{DialContext: ln.dial}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = srv.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://gateway/v1/chat/completions",
		strings.NewReader(`{"model":"default-chat","messages":[{"role":"user","content":"hello there"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	start := time.Now()
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, Content-Type %q; want 200 text/event-stream", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if res.ContentLength != -1 || res.ProtoMajor != 1 {
		t.Errorf("Content-Length %d, protocol %s; want an unsized HTTP/1.1 stream", res.ContentLength, res.Proto)
	}

	var events []string
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			events = append(events, data)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("reading the stream after %d events: %v", len(events), err)
	}
	if elapsed := time.Since(start); elapsed <= readTimeout {
		t.Fatalf("stream took %v, want longer than the %v read timeout", elapsed, readTimeout)
	}
	// Role, four words, finish, [DONE].
	if len(events) != 7 || events[len(events)-1] != "[DONE]" {
		t.Errorf("events = %q, want 7 ending with [DONE]", events)
	}
	if ev := <-usage; ev.Outcome != store.OutcomeSuccess || ev.ErrorCode != "" {
		t.Errorf("usage event = %+v, want success", ev)
	}
}
