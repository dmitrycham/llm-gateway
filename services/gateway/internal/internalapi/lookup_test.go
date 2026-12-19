package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// lookupEnv is the lookup handler behind the same middleware as on the internal listener.
type lookupEnv struct {
	h    http.Handler
	gens *fakeGenerations
	logs *bytes.Buffer
}

func newLookupEnv() *lookupEnv {
	e := &lookupEnv{gens: &fakeGenerations{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.h = chatChain(internalapi.NewLookup(e.gens, 10*time.Second, logger))
	return e
}

// newLookupRequest is a valid lookup of the test key.
func newLookupRequest(ctx context.Context) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/internal/v1/generations/lookup", http.NoBody)
	req.Header.Set(internalapi.WorkspaceIDHeader, testWorkspaceID)
	req.Header.Set(requestid.Header, testRequestID)
	req.Header.Set(internalapi.DeadlineHeader, "5000")
	req.Header.Set(keyHashHeader, testKeyHash)
	req.Header.Set(requestHashHeader, testRequestHash)
	return req
}

var storedResult = json.RawMessage(`{"content":"stored answer","finish_reason":"stop","provider":"ollama","model":"m",` +
	`"usage":{"input_tokens":11,"output_tokens":5,"cache_write_tokens":2,"cache_read_tokens":1},"usage_source":"estimated"}`)

// Every row of the lookup table of gateway.yaml.
func TestLookupTable(t *testing.T) {
	live := time.Now().Add(time.Hour)
	cases := map[string]struct {
		rec  *fakeRecord // nil: no record
		hash string      // the request hash header; the test one when empty
		// check inspects the reply.
		check func(t *testing.T, rr *httptest.ResponseRecorder)
	}{
		"completed": {
			rec: &fakeRecord{state: store.GenerationCompleted, result: storedResult, metadata: json.RawMessage(`{"s":{"a":1}}`)},
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				got := decodeReply(t, rr)
				if !got.Replayed || got.Content != "stored answer" || got.FinishReason != "stop" || got.Provider != "ollama" ||
					got.Model != "m" || got.UsageSource != "estimated" || got.RequestID != testRequestID || got.LatencyMs < 0 {
					t.Errorf("reply = %+v", got)
				}
				if got.Usage.InputTokens != 11 || got.Usage.OutputTokens != 5 || got.Usage.CacheWriteTokens != 2 || got.Usage.CacheReadTokens != 1 {
					t.Errorf("usage = %+v, want the stored counts", got.Usage)
				}
				if string(got.ClientMetadata) != `{"s":{"a":1}}` {
					t.Errorf("client_metadata = %s", got.ClientMetadata)
				}
				if rr.Header().Get("Content-Type") != "application/json" || rr.Header().Get(requestid.Header) != testRequestID {
					t.Errorf("headers = %v", rr.Header())
				}
			},
		},
		"completed without metadata": {
			rec: &fakeRecord{state: store.GenerationCompleted, result: storedResult},
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(rr.Body.Bytes(), &fields); err != nil {
					t.Fatal(err)
				}
				if _, ok := fields["client_metadata"]; ok || rr.Code != http.StatusOK {
					t.Errorf("reply = %d %s, want 200 without client_metadata", rr.Code, rr.Body)
				}
			},
		},
		"final failure": {
			rec: &fakeRecord{state: store.GenerationFailed, errorCode: apierror.CodeProviderError},
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				assertAPIError(t, rr, http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, false, "")
			},
		},
		"processing, lease live": {
			rec: &fakeRecord{state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: live},
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				env := assertAPIError(t, rr, http.StatusConflict, apierror.TypeInvalidRequest, apierror.CodeRequestInProgress, true, "")
				if env.Error.Message != "A request with this idempotency key is still being processed" {
					t.Errorf("message = %q", env.Error.Message)
				}
				if got := rr.Header().Get("Retry-After"); got != "5" {
					t.Errorf("Retry-After = %q, want 5", got)
				}
			},
		},
		"no record": {check: wantNotFound},
		"processing, lease ended": {
			rec:   &fakeRecord{state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(-time.Second)},
			check: wantNotFound,
		},
		"retryable failure": {
			rec:   &fakeRecord{state: store.GenerationFailed, errorCode: apierror.CodeTimeout, retryable: true},
			check: wantNotFound,
		},
		"different request hash, completed": {
			rec: &fakeRecord{state: store.GenerationCompleted, result: storedResult}, hash: strings.Repeat("99", 32),
			check: wantKeyReuse,
		},
		"different request hash, processing": {
			rec:  &fakeRecord{state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: live},
			hash: strings.Repeat("99", 32), check: wantKeyReuse,
		},
		"different request hash, final failure": {
			rec:  &fakeRecord{state: store.GenerationFailed, errorCode: apierror.CodeProviderError},
			hash: strings.Repeat("99", 32), check: wantKeyReuse,
		},
		"different request hash, retryable failure": {
			rec:  &fakeRecord{state: store.GenerationFailed, errorCode: apierror.CodeTimeout, retryable: true},
			hash: strings.Repeat("99", 32), check: wantKeyReuse,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newLookupEnv()
			var before fakeRecord
			if tc.rec != nil {
				e.gens.seed(*tc.rec)
				before, _ = e.gens.get()
			}
			req := newLookupRequest(t.Context())
			if tc.hash != "" {
				req.Header.Set(requestHashHeader, tc.hash)
			}
			tc.check(t, serve(e.h, req))

			// A lookup changes nothing and writes nothing.
			if after, _ := e.gens.get(); tc.rec != nil && !reflect.DeepEqual(before, after) {
				t.Errorf("record = %+v, want it unchanged from %+v", after, before)
			}
			if n := e.gens.claimCount() + len(e.gens.finishCalls()); n != 0 {
				t.Errorf("claims and finishes = %d, want 0", n)
			}
		})
	}
}

func wantNotFound(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	env := assertAPIError(t, rr, http.StatusNotFound, apierror.TypeInvalidRequest, apierror.CodeNotFound, false, "")
	if env.Error.Message != "No stored generation for this key" {
		t.Errorf("message = %q", env.Error.Message)
	}
}

func wantKeyReuse(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	env := assertAPIError(t, rr, http.StatusUnprocessableEntity, apierror.TypeInvalidRequest,
		apierror.CodeIdempotencyKeyReuse, false, requestHashHeader)
	if env.Error.Message != "This idempotency key was already used with a different request" {
		t.Errorf("message = %q", env.Error.Message)
	}
}

// The lookup of a replayed result has the same body as generate's replay.
func TestLookupMatchesGenerateReplay(t *testing.T) {
	g := newChatEnv(localEntry(), answering())
	serve(g.h, keyedRequest(t.Context(), internalChatBody("generate", `"client_metadata":{"k":[1,2]}`)))
	replayed := decodeReply(t, serve(g.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))

	e := newLookupEnv()
	e.gens = g.gens
	e.h = chatChain(internalapi.NewLookup(g.gens, 10*time.Second, slog.New(slog.DiscardHandler)))
	looked := decodeReply(t, serve(e.h, newLookupRequest(t.Context())))
	looked.LatencyMs, replayed.LatencyMs = 0, 0
	if !reflect.DeepEqual(looked, replayed) {
		t.Errorf("lookup = %+v,\ngenerate replay = %+v", looked, replayed)
	}
}

// Retry-After of a lookup 409 is the lease time left, rounded up, from 1 to 5 seconds.
func TestLookupInProgressRetryAfter(t *testing.T) {
	cases := map[string]struct {
		left time.Duration
		want string
	}{
		"half a second": {500 * time.Millisecond, "1"},
		"two seconds":   {2 * time.Second, "2"},
		"2.1 seconds":   {2100 * time.Millisecond, "3"},
		"a minute":      {time.Minute, "5"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newLookupEnv()
				e.gens.seed(fakeRecord{state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(tc.left)})
				rr := serve(e.h, newLookupRequest(t.Context()))
				if got := rr.Header().Get("Retry-After"); rr.Code != http.StatusConflict || got != tc.want {
					t.Errorf("status %d, Retry-After %q; want 409 and %q", rr.Code, got, tc.want)
				}
			})
		})
	}
}

// Each missing or malformed header is a 400 that names it, and checks run in the order of
// the chat route: the three required headers, the two hashes, then deadline 0.
func TestLookupHeaders(t *testing.T) {
	upper := strings.ToUpper(testKeyHash)
	cases := map[string]struct {
		mutate func(h http.Header)
		status int
		param  string
	}{
		"valid":                        {mutate: func(http.Header) {}, status: http.StatusNotFound},
		"no workspace":                 {mutate: func(h http.Header) { h.Del(internalapi.WorkspaceIDHeader) }, status: 400, param: internalapi.WorkspaceIDHeader},
		"bad workspace":                {mutate: func(h http.Header) { h.Set(internalapi.WorkspaceIDHeader, "nope") }, status: 400, param: internalapi.WorkspaceIDHeader},
		"bad request ID":               {mutate: func(h http.Header) { h.Set(requestid.Header, "nope") }, status: 400, param: requestid.Header},
		"no deadline":                  {mutate: func(h http.Header) { h.Del(internalapi.DeadlineHeader) }, status: 400, param: internalapi.DeadlineHeader},
		"negative deadline":            {mutate: func(h http.Header) { h.Set(internalapi.DeadlineHeader, "-1") }, status: 400, param: internalapi.DeadlineHeader},
		"no key hash":                  {mutate: func(h http.Header) { h.Del(keyHashHeader) }, status: 400, param: keyHashHeader},
		"no request hash":              {mutate: func(h http.Header) { h.Del(requestHashHeader) }, status: 400, param: requestHashHeader},
		"empty key hash":               {mutate: func(h http.Header) { h.Set(keyHashHeader, "") }, status: 400, param: keyHashHeader},
		"empty request hash":           {mutate: func(h http.Header) { h.Set(requestHashHeader, "") }, status: 400, param: requestHashHeader},
		"uppercase key hash":           {mutate: func(h http.Header) { h.Set(keyHashHeader, upper) }, status: 400, param: keyHashHeader},
		"short request hash":           {mutate: func(h http.Header) { h.Set(requestHashHeader, testRequestHash[:63]) }, status: 400, param: requestHashHeader},
		"long key hash":                {mutate: func(h http.Header) { h.Set(keyHashHeader, testKeyHash+"0") }, status: 400, param: keyHashHeader},
		"not hex request hash":         {mutate: func(h http.Header) { h.Set(requestHashHeader, testRequestHash[:63]+"g") }, status: 400, param: requestHashHeader},
		"key hash sent twice":          {mutate: func(h http.Header) { h.Add(keyHashHeader, testKeyHash) }, status: 400, param: keyHashHeader},
		"request hash sent twice":      {mutate: func(h http.Header) { h.Add(requestHashHeader, testRequestHash) }, status: 400, param: requestHashHeader},
		"deadline 0":                   {mutate: func(h http.Header) { h.Set(internalapi.DeadlineHeader, "0") }, status: http.StatusGatewayTimeout},
		"deadline 0, no key hash":      {mutate: func(h http.Header) { h.Set(internalapi.DeadlineHeader, "0"); h.Del(keyHashHeader) }, status: 400, param: keyHashHeader},
		"deadline 0, bad workspace":    {mutate: func(h http.Header) { h.Set(internalapi.DeadlineHeader, "0"); h.Set(internalapi.WorkspaceIDHeader, "x") }, status: 400, param: internalapi.WorkspaceIDHeader},
		"bad workspace and no hashes":  {mutate: func(h http.Header) { h.Set(internalapi.WorkspaceIDHeader, "x"); h.Del(keyHashHeader) }, status: 400, param: internalapi.WorkspaceIDHeader},
		"no key hash, bad request one": {mutate: func(h http.Header) { h.Del(keyHashHeader); h.Set(requestHashHeader, "x") }, status: 400, param: keyHashHeader},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newLookupEnv()
			req := newLookupRequest(t.Context())
			tc.mutate(req.Header)
			rr := serve(e.h, req)
			switch tc.status {
			case http.StatusNotFound:
				wantNotFound(t, rr)
			case http.StatusGatewayTimeout:
				assertAPIError(t, rr, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, true, "")
			default:
				assertAPIError(t, rr, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeInvalidRequest, false, tc.param)
			}
			if tc.status != http.StatusNotFound && e.gens.lookupCount() != 0 {
				t.Error("the store was consulted for a refused request")
			}
			for _, v := range []string{testKeyHash, testRequestHash, upper} {
				if strings.Contains(rr.Body.String(), v) {
					t.Errorf("body repeats a header value: %s", rr.Body)
				}
			}
		})
	}
}

// A store failure is a retryable 503, a deadline that ends during the lookup a retryable 504,
// and a client that left gets no reply.
func TestLookupStoreFailures(t *testing.T) {
	t.Run("store failure", func(t *testing.T) {
		e := newLookupEnv()
		e.gens.lookupErr = errors.New("connection refused")
		rr := serve(e.h, newLookupRequest(t.Context()))
		env := assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true, "")
		if env.Error.Details["dependency"] != "postgres" {
			t.Errorf("details = %v", env.Error.Details)
		}
		if strings.Contains(rr.Body.String(), "connection refused") {
			t.Errorf("the store's error reached the body: %s", rr.Body)
		}
		if n := len(logRecords(t, e.logs, "generation lookup failed")); n != 1 {
			t.Errorf("error logs = %d, want 1", n)
		}
	})
	t.Run("deadline ends during the lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newLookupEnv()
			e.gens.onLookup = func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}
			req := newLookupRequest(t.Context())
			req.Header.Set(internalapi.DeadlineHeader, "1000")
			assertAPIError(t, serve(e.h, req), http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, true, "")
		})
	})
	t.Run("lookup timeout below the deadline is a 503", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newLookupEnv()
			e.gens.onLookup = func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}
			assertAPIError(t, serve(e.h, newLookupRequest(t.Context())), http.StatusServiceUnavailable, apierror.TypeAPI,
				apierror.CodeDependencyUnavailable, true, "")
		})
	})
	t.Run("client gone before the lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		e := newLookupEnv()
		if rr := serve(e.h, newLookupRequest(ctx)); rr.Body.Len() != 0 {
			t.Errorf("body = %q, want nothing", rr.Body)
		}
	})
	t.Run("client gone during the lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := newLookupEnv()
		e.gens.seed(fakeRecord{state: store.GenerationCompleted, result: storedResult})
		e.gens.onLookup = func(context.Context) error { cancel(); return nil }
		if rr := serve(e.h, newLookupRequest(ctx)); rr.Body.Len() != 0 {
			t.Errorf("body = %q, want nothing for a client that left", rr.Body)
		}
	})
	t.Run("client gone, record missing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := newLookupEnv()
		e.gens.onLookup = func(context.Context) error { cancel(); return nil }
		if rr := serve(e.h, newLookupRequest(ctx)); rr.Body.Len() != 0 {
			t.Errorf("body = %q, want no 404 for a client that left", rr.Body)
		}
	})
}

// A stored result that cannot be read is a retryable 503, logged without its content.
func TestLookupCorruptResult(t *testing.T) {
	e := newLookupEnv()
	e.gens.seed(fakeRecord{state: store.GenerationCompleted, result: json.RawMessage(`{"content":"SECRET-TEXT"`)})
	rr := serve(e.h, newLookupRequest(t.Context()))
	assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true, "")
	if strings.Contains(e.logs.String(), "SECRET-TEXT") || strings.Contains(rr.Body.String(), "SECRET-TEXT") {
		t.Errorf("the stored content leaked:\nlogs %s\nbody %s", e.logs, rr.Body)
	}
}

// The workspace is part of the key: the same hash in another workspace is another record.
func TestLookupWorkspaceIsolation(t *testing.T) {
	const otherWorkspaceID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2c"
	e := newLookupEnv()
	e.gens.seed(fakeRecord{state: store.GenerationCompleted, result: storedResult})
	req := newLookupRequest(t.Context())
	req.Header.Set(internalapi.WorkspaceIDHeader, otherWorkspaceID)
	wantNotFound(t, serve(e.h, req))
}

// No hash or stored text reaches a log line on a lookup.
func TestLookupLogsHoldNoContent(t *testing.T) {
	e := newLookupEnv()
	e.gens.seed(fakeRecord{state: store.GenerationCompleted, result: storedResult, metadata: json.RawMessage(`{"m":"META-9"}`)})
	serve(e.h, newLookupRequest(t.Context()))
	for _, m := range []string{testKeyHash, testRequestHash, "stored answer", "META-9"} {
		if strings.Contains(e.logs.String(), m) {
			t.Errorf("logs contain %q:\n%s", m, e.logs)
		}
	}
	if n := len(logRecords(t, e.logs, "generation replayed")); n != 1 {
		t.Errorf("replay log lines = %d, want 1", n)
	}
}
