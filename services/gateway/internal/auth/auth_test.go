package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// fakeLookup knows one key. It records every hash it receives.
type fakeLookup struct {
	mu     sync.Mutex
	hashes [][]byte
	known  []byte
	p      store.Principal
	err    error // returned for every lookup when set
}

func (f *fakeLookup) LookupKey(_ context.Context, keyHash []byte) (store.Principal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hashes = append(f.hashes, bytes.Clone(keyHash))
	switch {
	case f.err != nil:
		return store.Principal{}, f.err
	case bytes.Equal(keyHash, f.known):
		return f.p, nil
	default:
		return store.Principal{}, store.ErrKeyNotFound
	}
}

func (f *fakeLookup) calls() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hashes
}

func newFake(t *testing.T) (*fakeLookup, string) {
	t.Helper()
	key, _, hash := apikey.Generate()
	return &fakeLookup{
		known: hash,
		p: store.Principal{
			KeyID:         uuid.Must(uuid.NewV7()),
			ApplicationID: uuid.Must(uuid.NewV7()),
			WorkspaceID:   uuid.Must(uuid.NewV7()),
		},
	}, key
}

type result struct {
	rec        *httptest.ResponseRecorder
	nextCalled bool
	principal  store.Principal
	hasP       bool
	logs       string
}

func serve(t *testing.T, lookup auth.KeyLookup, authorization []string) result {
	t.Helper()
	return serveCtx(t.Context(), t, lookup, authorization)
}

// serveCtx serves one request with ctx as its context. The logger records every level.
func serveCtx(ctx context.Context, t *testing.T, lookup auth.KeyLookup, authorization []string) result {
	t.Helper()
	var res result
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res.nextCalled = true
		res.principal, res.hasP = auth.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	h := requestid.Middleware(auth.Middleware(lookup, logger)(next))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", http.NoBody)
	for _, v := range authorization {
		req.Header.Add("Authorization", v)
	}
	res.rec = httptest.NewRecorder()
	h.ServeHTTP(res.rec, req)
	res.logs = logs.String()
	return res
}

func TestMiddlewareRejectsMissingOrInvalidKey(t *testing.T) {
	fake, valid := newFake(t)
	unknown, _, _ := apikey.Generate()
	cases := map[string]struct {
		header     []string
		wantLookup bool // whether the header is well-formed enough to reach the lookup
	}{
		"no header":                {header: nil},
		"empty header":             {header: []string{""}},
		"basic scheme":             {header: []string{"Basic dXNlcjpwYXNz"}},
		"basic scheme with key":    {header: []string{"Basic " + valid}},
		"bearer without space":     {header: []string{"Bearer"}},
		"bearer with empty key":    {header: []string{"Bearer "}},
		"bearer whitespace only":   {header: []string{"Bearer    "}},
		"bearer tab separator":     {header: []string{"Bearer\t" + valid}},
		"key without scheme":       {header: []string{valid}},
		"scheme prefix only":       {header: []string{"Bear " + valid}},
		"unknown key":              {header: []string{"Bearer " + unknown}, wantLookup: true},
		"non-lgw key":              {header: []string{"Bearer sk-abc"}, wantLookup: true},
		"key with trailing junk":   {header: []string{"Bearer " + valid + " x"}, wantLookup: true},
		"key truncated by one":     {header: []string{"Bearer " + valid[:len(valid)-1]}, wantLookup: true},
		"display prefix as a key":  {header: []string{"Bearer " + valid[:apikey.DisplayLen]}, wantLookup: true},
		"wrapped not-found error":  {header: []string{"Bearer " + valid}, wantLookup: true},
		"bearer upper case scheme": {header: []string{"BEARER " + unknown}, wantLookup: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var lookup auth.KeyLookup = fake
			if name == "wrapped not-found error" {
				lookup = &fakeLookup{err: fmt.Errorf("store: lookup key: %w", store.ErrKeyNotFound)}
			}
			before := len(fake.calls())
			res := serve(t, lookup, tc.header)

			if res.nextCalled {
				t.Error("next was called")
			}
			assertError(t, res.rec, http.StatusUnauthorized, apierror.TypeAuthentication, apierror.CodeUnauthenticated, false)
			if got := res.rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", got)
			}
			if lookup == fake {
				if called := len(fake.calls()) > before; called != tc.wantLookup {
					t.Errorf("lookup called = %v, want %v", called, tc.wantLookup)
				}
			}
			if strings.Contains(res.rec.Body.String(), valid) {
				t.Error("response body contains the key")
			}
		})
	}
}

func TestMiddlewareAcceptsValidKey(t *testing.T) {
	for name, header := range map[string]string{
		"canonical":         "Bearer %s",
		"lower case scheme": "bearer %s",
		"mixed case scheme": "bEaReR %s",
		"extra spaces":      "Bearer   %s  ",
		"trailing tab":      "Bearer %s\t",
	} {
		t.Run(name, func(t *testing.T) {
			fake, key := newFake(t)
			res := serve(t, fake, []string{fmt.Sprintf(header, key)})

			if !res.nextCalled {
				t.Fatalf("next was not called: status %d, body %s", res.rec.Code, res.rec.Body)
			}
			if res.rec.Code != http.StatusNoContent {
				t.Errorf("status = %d, want next's 204", res.rec.Code)
			}
			if !res.hasP || !reflect.DeepEqual(res.principal, fake.p) {
				t.Errorf("FromContext = %+v, %v; want %+v, true", res.principal, res.hasP, fake.p)
			}
			calls := fake.calls()
			if len(calls) != 1 || !bytes.Equal(calls[0], apikey.Hash(key)) {
				t.Errorf("lookup got %x, want exactly apikey.Hash(key) %x", calls, apikey.Hash(key))
			}
		})
	}
}

func TestMiddlewareLookupFailure(t *testing.T) {
	_, key := newFake(t)
	dbErr := errors.New("dial tcp postgres:5432: connection refused")
	fake := &fakeLookup{err: dbErr}
	res := serve(t, fake, []string{"Bearer " + key})

	if res.nextCalled {
		t.Error("next was called after a failed lookup")
	}
	assertError(t, res.rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true)
	if got := res.rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("WWW-Authenticate = %q on a 503, want none", got)
	}
	if strings.Contains(res.rec.Body.String(), "postgres") {
		t.Errorf("body leaks the internal error: %s", res.rec.Body)
	}
	if !strings.Contains(res.logs, "api key lookup failed") || !strings.Contains(res.logs, "connection refused") {
		t.Errorf("logs lack the lookup error:\n%s", res.logs)
	}
	if strings.Contains(res.logs, key) {
		t.Error("logs contain the key")
	}
	errs := records(t, res.logs, "ERROR")
	if len(errs) != 1 {
		t.Fatalf("got %d ERROR records, want 1:\n%s", len(errs), res.logs)
	}
	if rid := res.rec.Header().Get(requestid.Header); errs[0]["request_id"] != rid {
		t.Errorf("ERROR record request_id = %v, want the X-Request-ID header %q", errs[0]["request_id"], rid)
	}
}

// ctxLookup answers with respond and records the context it received.
type ctxLookup struct {
	mu      sync.Mutex
	calls   int
	gotCtx  context.Context
	respond func(ctx context.Context) error
}

func (f *ctxLookup) LookupKey(ctx context.Context, _ []byte) (store.Principal, error) {
	f.mu.Lock()
	f.calls++
	f.gotCtx = ctx
	f.mu.Unlock()
	return store.Principal{}, f.respond(ctx)
}

// The lookup is bounded by LookupTimeout, and a timeout is a 503 like any failed lookup.
// The fake returns the timeout error at once instead of waiting LookupTimeout; the
// deadline of the context it received shows that the middleware set the bound.
func TestMiddlewareLookupTimeout(t *testing.T) {
	_, key := newFake(t)
	fake := &ctxLookup{respond: func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("lookup context has no deadline")
		}
		return fmt.Errorf("store: lookup key: %w", context.DeadlineExceeded)
	}}
	before := time.Now()
	res := serve(t, fake, []string{"Bearer " + key})
	after := time.Now()

	if fake.calls != 1 {
		t.Fatalf("lookup called %d times, want 1", fake.calls)
	}
	deadline, ok := fake.gotCtx.Deadline()
	if !ok {
		t.Fatal("lookup context has no deadline")
	}
	if deadline.After(after.Add(auth.LookupTimeout)) || deadline.Before(before.Add(auth.LookupTimeout)) {
		t.Errorf("lookup deadline = now%+v, want now+LookupTimeout (%v)", deadline.Sub(before), auth.LookupTimeout)
	}
	// The middleware cancels the lookup context once the lookup returns.
	if fake.gotCtx.Err() == nil {
		t.Error("lookup context still live after the request")
	}
	if res.nextCalled {
		t.Error("next was called after a timed-out lookup")
	}
	assertError(t, res.rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true)
	if len(records(t, res.logs, "ERROR")) != 1 {
		t.Errorf("want one ERROR record for the timeout:\n%s", res.logs)
	}
}

// A request deadline shorter than LookupTimeout is kept: the lookup never outlives it.
func TestMiddlewareLookupKeepsShorterRequestDeadline(t *testing.T) {
	fake, key := newFake(t)
	var got time.Time
	lookup := &ctxLookup{respond: func(ctx context.Context) error {
		got, _ = ctx.Deadline()
		_, err := fake.LookupKey(ctx, apikey.Hash(key))
		return err
	}}
	reqDeadline := time.Now().Add(auth.LookupTimeout / 4)
	ctx, cancel := context.WithDeadline(t.Context(), reqDeadline)
	defer cancel()
	serveCtx(ctx, t, lookup, []string{"Bearer " + key})
	if !got.Equal(reqDeadline) {
		t.Errorf("lookup deadline = %v, want the request deadline %v", got, reqDeadline)
	}
}

// When the client is gone, nobody reads a reply: the middleware writes nothing and logs
// at DEBUG, not ERROR.
func TestMiddlewareLookupClientGone(t *testing.T) {
	_, key := newFake(t)
	cases := map[string]func(ctx context.Context) error{
		"lookup returns ctx.Err":  func(ctx context.Context) error { return ctx.Err() },
		"lookup returns db error": func(context.Context) error { return errors.New("conn closed") },
		"lookup returns wrapped":  func(ctx context.Context) error { return fmt.Errorf("store: lookup key: %w", ctx.Err()) },
	}
	for name, respond := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			fake := &ctxLookup{respond: respond}
			res := serveCtx(ctx, t, fake, []string{"Bearer " + key})

			if fake.calls != 1 {
				t.Errorf("lookup called %d times, want 1", fake.calls)
			}
			if res.nextCalled {
				t.Error("next was called")
			}
			if res.rec.Body.Len() != 0 {
				t.Errorf("body = %q, want nothing written", res.rec.Body.String())
			}
			if res.rec.Flushed {
				t.Error("response was flushed")
			}
			for _, h := range []string{"WWW-Authenticate", "Content-Type", apierror.ShouldRetryHeader} {
				if got := res.rec.Header().Get(h); got != "" {
					t.Errorf("%s = %q, want none", h, got)
				}
			}
			if errs := records(t, res.logs, "ERROR"); len(errs) != 0 {
				t.Errorf("got ERROR records for a cancelled request:\n%s", res.logs)
			}
			debug := records(t, res.logs, "DEBUG")
			if len(debug) != 1 || debug[0]["msg"] != "api key lookup cancelled" {
				t.Fatalf("want one DEBUG \"api key lookup cancelled\" record:\n%s", res.logs)
			}
			if rid := res.rec.Header().Get(requestid.Header); debug[0]["request_id"] != rid {
				t.Errorf("DEBUG record request_id = %v, want %q", debug[0]["request_id"], rid)
			}
		})
	}
}

// records returns the JSON log records at level.
func records(t *testing.T, logs, level string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if rec["level"] == level {
			out = append(out, rec)
		}
	}
	return out
}

func TestFromContextWithoutPrincipal(t *testing.T) {
	if p, ok := auth.FromContext(t.Context()); ok || !reflect.DeepEqual(p, store.Principal{}) {
		t.Errorf("FromContext(empty) = %+v, %v; want zero, false", p, ok)
	}
}

func serveServiceToken(t *testing.T, expected string, authorization []string) (rec *httptest.ResponseRecorder, nextCalled bool) {
	t.Helper()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusNoContent)
	})
	h := requestid.Middleware(auth.ServiceTokenMiddleware(expected)(next))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/v1/embeddings", http.NoBody)
	for _, v := range authorization {
		req.Header.Add("Authorization", v)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, nextCalled
}

func TestServiceTokenMiddlewareRejectsInvalid(t *testing.T) {
	const secret = "test-service-token-value-12345"
	cases := map[string]struct {
		expected string
		headers  []string
	}{
		"missing header":              {expected: secret},
		"empty header":                {expected: secret, headers: []string{""}},
		"basic scheme":                {expected: secret, headers: []string{"Basic dXNlcjpwYXNz"}},
		"basic scheme with token":     {expected: secret, headers: []string{"Basic " + secret}},
		"token without scheme":        {expected: secret, headers: []string{secret}},
		"bearer without space":        {expected: secret, headers: []string{"Bearer"}},
		"bearer empty token":          {expected: secret, headers: []string{"Bearer "}},
		"bearer whitespace only":      {expected: secret, headers: []string{"Bearer    "}},
		"bearer tab separator":        {expected: secret, headers: []string{"Bearer\t" + secret}},
		"wrong token":                 {expected: secret, headers: []string{"Bearer wrong-token"}},
		"wrong token same length":     {expected: secret, headers: []string{"Bearer test-service-token-value-99999"}},
		"token truncated by one":      {expected: secret, headers: []string{"Bearer " + secret[:len(secret)-1]}},
		"token with trailing junk":    {expected: secret, headers: []string{"Bearer " + secret + " extra"}},
		"multiple headers first bad":  {expected: secret, headers: []string{"Bearer wrong", "Bearer " + secret}},
		"empty configured with token": {expected: "", headers: []string{"Bearer " + secret}},
		"empty configured no header":  {expected: ""},
		"empty configured empty":      {expected: "", headers: []string{"Bearer "}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec, nextCalled := serveServiceToken(t, tc.expected, tc.headers)
			if nextCalled {
				t.Error("next was called")
			}
			assertError(t, rec, http.StatusUnauthorized, apierror.TypeAuthentication, apierror.CodeUnauthenticated, false)
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", got)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Error("response body leaks the service token")
			}
		})
	}
}

func TestServiceTokenMiddlewareAcceptsValid(t *testing.T) {
	const secret = "test-service-token-value-12345"
	cases := map[string]string{
		"canonical":         "Bearer " + secret,
		"lower case scheme": "bearer " + secret,
		"mixed case scheme": "bEaReR " + secret,
		"extra spaces":      "Bearer   " + secret + "  ",
		"trailing tab":      "Bearer " + secret + "\t",
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			rec, nextCalled := serveServiceToken(t, secret, []string{header})
			if !nextCalled {
				t.Fatalf("next was not called: status %d, body %s", rec.Code, rec.Body)
			}
			if rec.Code != http.StatusNoContent {
				t.Errorf("status = %d, want next's 204", rec.Code)
			}
		})
	}
}

func assertError(t *testing.T, rec *httptest.ResponseRecorder, status int, typ, code string, retryable bool) {
	t.Helper()
	if rec.Code != status {
		t.Errorf("status = %d, want %d", rec.Code, status)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got, want := rec.Header().Get(apierror.ShouldRetryHeader), fmt.Sprint(retryable); got != want {
		t.Errorf("%s = %q, want %q", apierror.ShouldRetryHeader, got, want)
	}
	var body struct {
		Error struct {
			Type      string  `json:"type"`
			Code      string  `json:"code"`
			Message   string  `json:"message"`
			Param     *string `json:"param"`
			Retryable bool    `json:"retryable"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	if body.Error.Type != typ || body.Error.Code != code || body.Error.Retryable != retryable {
		t.Errorf("error = %+v, want type %q, code %q, retryable %v", body.Error, typ, code, retryable)
	}
	if body.Error.Message == "" {
		t.Error("error.message is empty")
	}
	rid := rec.Header().Get(requestid.Header)
	if rid == "" || body.RequestID != rid {
		t.Errorf("request_id = %q, want the X-Request-ID response header %q", body.RequestID, rid)
	}
}
