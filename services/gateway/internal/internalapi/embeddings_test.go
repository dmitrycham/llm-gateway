package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const (
	testWorkspaceID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
	testRequestID   = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b"
	testULID        = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
)

type recordedAttempt struct {
	usage  store.UsageEvent
	audit  store.AuditEvent
	ctxErr error
}

type fakeRecorder struct {
	mu    sync.Mutex
	calls []recordedAttempt
	err   error
	// delay is how long each RecordAttempt takes (a slow usage insert); set it only in a
	// test that runs inside a synctest bubble.
	delay time.Duration
}

func (f *fakeRecorder) RecordAttempt(ctx context.Context, u store.UsageEvent, a store.AuditEvent) error {
	if f.delay > 0 {
		<-time.After(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recordedAttempt{usage: u, audit: a, ctxErr: ctx.Err()})
	return f.err
}

func (f *fakeRecorder) all() []recordedAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

type observedAttempt struct {
	model   string
	adapter string
	result  string
}

type fakeObserver struct {
	mu    sync.Mutex
	calls []observedAttempt
}

func (f *fakeObserver) ObserveAttempt(model, adapter, result string, _ time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, observedAttempt{model: model, adapter: adapter, result: result})
}

func (f *fakeObserver) all() []observedAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

type stubEmbedder struct {
	mu      sync.Mutex
	calls   int
	lastReq provider.EmbeddingRequest
	lastCtx context.Context
	fn      func(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error)
}

func (s *stubEmbedder) Embed(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
	s.mu.Lock()
	s.calls++
	s.lastReq = req
	s.lastCtx = ctx
	fn := s.fn
	s.mu.Unlock()
	return fn(ctx, req)
}

func defaultConfig() internalapi.EmbeddingConfig {
	return internalapi.EmbeddingConfig{
		ProviderName: catalog.ProviderMock,
		Model:        "embed",
		Dimensions:   4,
		MaxBatchSize: 3,
		MaxDeadline:  10 * time.Second,
	}
}

func newChain(embedder provider.EmbeddingProvider, cfg internalapi.EmbeddingConfig,
	rec internalapi.AttemptRecorder, obs internalapi.AttemptObserver, logger *slog.Logger,
) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	h := internalapi.NewEmbeddings(embedder, cfg, rec, obs, logger)
	return internalapi.Arrival(requestid.Middleware(h))
}

func newValidRequest(ctx context.Context, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/v1/embeddings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(internalapi.WorkspaceIDHeader, testWorkspaceID)
	req.Header.Set(requestid.Header, testRequestID)
	req.Header.Set(internalapi.DeadlineHeader, "5000")
	return req
}

type errorEnvelope struct {
	Error struct {
		Type      string         `json:"type"`
		Code      string         `json:"code"`
		Message   string         `json:"message"`
		Param     *string        `json:"param"`
		Retryable bool           `json:"retryable"`
		Details   map[string]any `json:"details"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

func assertAPIError(t *testing.T, rec *httptest.ResponseRecorder, status int, typ, code string, retryable bool, wantParam string) errorEnvelope {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got, want := rec.Header().Get(apierror.ShouldRetryHeader), strconv.FormatBool(retryable); got != want {
		t.Errorf("%s = %q, want %q", apierror.ShouldRetryHeader, got, want)
	}
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	if env.Error.Type != typ || env.Error.Code != code || env.Error.Retryable != retryable {
		t.Errorf("error = %+v, want type=%q code=%q retryable=%v", env.Error, typ, code, retryable)
	}
	if env.Error.Message == "" {
		t.Error("error.message is empty")
	}
	if wantParam == "" {
		if env.Error.Param != nil {
			t.Errorf("error.param = %q, want nil", *env.Error.Param)
		}
	} else if env.Error.Param == nil || *env.Error.Param != wantParam {
		t.Errorf("error.param = %v, want %q", env.Error.Param, wantParam)
	}
	rid := rec.Header().Get(requestid.Header)
	if !requestid.Valid(rid) || env.RequestID != rid {
		t.Errorf("request_id = %q, header X-Request-ID = %q; want matching valid ID", env.RequestID, rid)
	}
	return env
}

func TestEmbeddingsHappyPaths(t *testing.T) {
	cases := map[string]struct {
		operation string
		requestID string
		texts     []string
	}{
		"embed_query with UUID": {
			operation: internalapi.OperationEmbedQuery,
			requestID: testRequestID,
			texts:     []string{"search query"},
		},
		"embed_document batch with ULID": {
			operation: internalapi.OperationEmbedDocument,
			requestID: testULID,
			texts:     []string{"first chunk", "second chunk here", "third"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &fakeRecorder{}
			obs := &fakeObserver{}
			cfg := defaultConfig()
			h := newChain(mock.New(0), cfg, rec, obs, nil)

			payload, err := json.Marshal(map[string]any{
				"operation": tc.operation,
				"texts":     tc.texts,
			})
			if err != nil {
				t.Fatal(err)
			}
			req := newValidRequest(t.Context(), string(payload))
			req.Header.Set(requestid.Header, tc.requestID)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			if got := rr.Header().Get(requestid.Header); got != tc.requestID {
				t.Errorf("X-Request-ID = %q, want %q", got, tc.requestID)
			}

			var resp struct {
				Vectors    [][]float64 `json:"vectors"`
				Provider   string      `json:"provider"`
				Model      string      `json:"model"`
				Dimensions int         `json:"dimensions"`
				Usage      struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
				UsageSource string `json:"usage_source"`
				RequestID   string `json:"request_id"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if len(resp.Vectors) != len(tc.texts) {
				t.Fatalf("got %d vectors, want %d", len(resp.Vectors), len(tc.texts))
			}
			for i, vec := range resp.Vectors {
				if len(vec) != cfg.Dimensions {
					t.Errorf("vector[%d] len = %d, want %d", i, len(vec), cfg.Dimensions)
				}
			}
			if resp.Provider != catalog.ProviderMock || resp.Model != cfg.Model || resp.Dimensions != cfg.Dimensions {
				t.Errorf("metadata = %+v", resp)
			}
			if resp.Usage.InputTokens <= 0 || resp.Usage.OutputTokens != 0 || resp.UsageSource != provider.UsageEstimated {
				t.Errorf("usage = %+v (%s)", resp.Usage, resp.UsageSource)
			}
			if resp.RequestID != tc.requestID {
				t.Errorf("request_id = %q, want %q", resp.RequestID, tc.requestID)
			}

			attempts := rec.all()
			if len(attempts) != 1 {
				t.Fatalf("got %d RecordAttempt calls, want 1", len(attempts))
			}
			u, a := attempts[0].usage, attempts[0].audit
			wantWS := uuid.MustParse(testWorkspaceID)
			if u.ApplicationID.Valid {
				t.Error("UsageEvent.ApplicationID.Valid = true, want false (NULL for internal calls)")
			}
			if u.WorkspaceID != wantWS || u.RequestID != tc.requestID || u.Operation != tc.operation ||
				u.Provider != cfg.ProviderName || u.Model != cfg.Model || u.Attempt != 1 ||
				u.Outcome != store.OutcomeSuccess || u.ErrorCode != "" {
				t.Errorf("UsageEvent = %+v", u)
			}
			// LGW-56: embeddings store input tokens only, as the reply reports them.
			if int(u.InputTokens) != resp.Usage.InputTokens || u.OutputTokens != 0 || u.CacheWriteTokens != 0 ||
				u.CacheReadTokens != 0 || u.UsageSource != provider.UsageEstimated {
				t.Errorf("usage row counts = %+v, want input %d estimated and nothing else", u, resp.Usage.InputTokens)
			}
			if a.ApplicationID.Valid {
				t.Error("AuditEvent.ApplicationID.Valid = true, want false")
			}
			if a.WorkspaceID != wantWS || a.RequestID != tc.requestID || a.Operation != tc.operation ||
				a.Provider != cfg.ProviderName || a.Model != cfg.Model || a.Attempt != 1 ||
				a.Locality != catalog.LocalityLocal || a.PIIMode != pii.ModeOff ||
				a.Outcome != store.OutcomeSuccess || a.ErrorCode != "" || len(a.PromptSHA256) != 32 {
				t.Errorf("AuditEvent = %+v (hash len %d)", a, len(a.PromptSHA256))
			}

			observed := obs.all()
			if len(observed) != 1 || observed[0] != (observedAttempt{model: cfg.Model, adapter: cfg.ProviderName, result: metrics.ResultSuccess}) {
				t.Errorf("ObserveAttempt = %+v", observed)
			}
		})
	}
}

// LGW-56: the usage row of an embedding call keeps the provider's input count and source;
// an output or cache count an adapter might report is not an embedding count.
func TestEmbeddingsUsageRow(t *testing.T) {
	cases := map[string]struct {
		usage  provider.Usage
		source string
		input  int32
	}{
		"provider counts": {
			usage:  provider.Usage{InputTokens: 14, OutputTokens: 9, CacheWriteTokens: 2, CacheReadTokens: 3},
			source: provider.UsageFromProvider, input: 14,
		},
		"no counts reported": {source: provider.UsageUnknown},
		"above int32 is clamped": {
			usage: provider.Usage{InputTokens: math.MaxInt32 + 10}, source: provider.UsageFromProvider, input: math.MaxInt32,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{
					Vectors: [][]float64{{1, 2, 3, 4}, {5, 6, 7, 8}}, Dimensions: 4, Provider: "ollama", Model: "embed",
					Usage: tc.usage, UsageSource: tc.source,
				}, nil
			}}
			rec := &fakeRecorder{}
			h := newChain(stub, defaultConfig(), rec, &fakeObserver{}, nil)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, newValidRequest(t.Context(), `{"operation":"embed_document","texts":["a","b"]}`))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", rr.Code, rr.Body)
			}
			attempts := rec.all()
			if len(attempts) != 1 {
				t.Fatalf("RecordAttempt calls = %d, want 1", len(attempts))
			}
			u := attempts[0].usage
			if u.InputTokens != tc.input || u.OutputTokens != 0 || u.CacheWriteTokens != 0 || u.CacheReadTokens != 0 ||
				u.UsageSource != tc.source {
				t.Errorf("usage row = %+v, want input %d, nothing else, source %q", u, tc.input, tc.source)
			}
		})
	}
}

func TestEmbeddingsHeaderValidation(t *testing.T) {
	validBody := `{"operation":"embed_query","texts":["hello"]}`
	cases := map[string]struct {
		mutate    func(*http.Request)
		status    int
		errType   string
		errCode   string
		retryable bool
		param     string
	}{
		"missing X-Request-ID": {
			mutate:  func(r *http.Request) { r.Header.Del(requestid.Header) },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   requestid.Header,
		},
		"invalid X-Request-ID": {
			mutate:  func(r *http.Request) { r.Header.Set(requestid.Header, "not-a-uuid-or-ulid") },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   requestid.Header,
		},
		"missing X-Workspace-ID": {
			mutate:  func(r *http.Request) { r.Header.Del(internalapi.WorkspaceIDHeader) },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   internalapi.WorkspaceIDHeader,
		},
		"invalid X-Workspace-ID": {
			mutate:  func(r *http.Request) { r.Header.Set(internalapi.WorkspaceIDHeader, "not-a-uuid") },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   internalapi.WorkspaceIDHeader,
		},
		"unhyphenated 32-char X-Workspace-ID": {
			mutate: func(r *http.Request) {
				r.Header.Set(internalapi.WorkspaceIDHeader, strings.ReplaceAll(testWorkspaceID, "-", ""))
			},
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   internalapi.WorkspaceIDHeader,
		},
		"missing X-Request-Deadline-Ms": {
			mutate:  func(r *http.Request) { r.Header.Del(internalapi.DeadlineHeader) },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   internalapi.DeadlineHeader,
		},
		"negative X-Request-Deadline-Ms": {
			mutate:  func(r *http.Request) { r.Header.Set(internalapi.DeadlineHeader, "-10") },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   internalapi.DeadlineHeader,
		},
		"non-int X-Request-Deadline-Ms": {
			mutate:  func(r *http.Request) { r.Header.Set(internalapi.DeadlineHeader, "5s") },
			status:  http.StatusBadRequest,
			errType: apierror.TypeInvalidRequest,
			errCode: apierror.CodeInvalidRequest,
			param:   internalapi.DeadlineHeader,
		},
		"zero X-Request-Deadline-Ms returns 504": {
			mutate:    func(r *http.Request) { r.Header.Set(internalapi.DeadlineHeader, "0") },
			status:    http.StatusGatewayTimeout,
			errType:   apierror.TypeTimeout,
			errCode:   apierror.CodeTimeout,
			retryable: true,
			param:     "",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				t.Error("embedder should not be called")
				return provider.EmbeddingResult{}, nil
			}}
			rec := &fakeRecorder{}
			h := newChain(stub, defaultConfig(), rec, nil, nil)
			req := newValidRequest(t.Context(), validBody)
			tc.mutate(req)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			assertAPIError(t, rr, tc.status, tc.errType, tc.errCode, tc.retryable, tc.param)
			if stub.calls != 0 {
				t.Errorf("embedder calls = %d, want 0", stub.calls)
			}
			if len(rec.all()) != 0 {
				t.Errorf("RecordAttempt calls = %d, want 0", len(rec.all()))
			}
		})
	}
}

func TestEmbeddingsDeadlineClampedToMaxDeadline(t *testing.T) {
	cases := map[string]string{
		"above max":      "60000",
		"int64 overflow": "999999999999999999999999999",
	}
	for name, headerVal := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := defaultConfig()
				cfg.MaxDeadline = 3 * time.Second
				var gotRemaining time.Duration
				stub := &stubEmbedder{fn: func(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
					d, ok := ctx.Deadline()
					if !ok {
						t.Error("embedder context has no deadline")
					}
					gotRemaining = time.Until(d)
					return mock.New(0).Embed(ctx, req)
				}}
				h := newChain(stub, cfg, nil, nil, nil)
				req := newValidRequest(t.Context(), `{"operation":"embed_query","texts":["hi"]}`)
				req.Header.Set(internalapi.DeadlineHeader, headerVal)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)

				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body.String())
				}
				if gotRemaining != cfg.MaxDeadline {
					t.Errorf("deadline remaining = %v, want clamped %v", gotRemaining, cfg.MaxDeadline)
				}
			})
		})
	}
}

func TestEmbeddingsDeadlineExpiredBeforeCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			t.Error("embedder must not be called after deadline expired")
			return provider.EmbeddingResult{}, nil
		}}
		h := internalapi.NewEmbeddings(stub, defaultConfig(), nil, nil, slog.New(slog.DiscardHandler))
		// Delay between Arrival and handler so the 50ms budget expires before Embed.
		chain := internalapi.Arrival(requestid.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(100 * time.Millisecond)
			h.ServeHTTP(w, r)
		})))

		req := newValidRequest(t.Context(), `{"operation":"embed_query","texts":["hi"]}`)
		req.Header.Set(internalapi.DeadlineHeader, "50")
		rr := httptest.NewRecorder()
		chain.ServeHTTP(rr, req)

		assertAPIError(t, rr, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, true, "")
		if stub.calls != 0 {
			t.Errorf("embedder calls = %d, want 0", stub.calls)
		}
	})
}

func TestEmbeddingsBodyValidation(t *testing.T) {
	oversized := `{"operation":"embed_query","texts":["` + strings.Repeat("a", 4<<20) + `"]}`
	cases := map[string]struct {
		body        string
		status      int
		code        string
		param       string
		wantDetails map[string]any
	}{
		"invalid json": {
			body:   `{not json`,
			status: http.StatusBadRequest,
			code:   apierror.CodeInvalidRequest,
		},
		"json array not object": {
			body:   `["a"]`,
			status: http.StatusBadRequest,
			code:   apierror.CodeInvalidRequest,
		},
		"json null": {
			body:   `null`,
			status: http.StatusBadRequest,
			code:   apierror.CodeInvalidRequest,
		},
		"oversized body": {
			body:   oversized,
			status: http.StatusBadRequest,
			code:   apierror.CodeInvalidRequest,
		},
		"unknown field": {
			body:   `{"operation":"embed_query","texts":["a"],"model":"nomic-embed-text"}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "model",
		},
		"missing operation": {
			body:   `{"texts":["a"]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "operation",
		},
		"null operation": {
			body:   `{"operation":null,"texts":["a"]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "operation",
		},
		"non-string operation": {
			body:   `{"operation":123,"texts":["a"]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "operation",
		},
		"invalid operation": {
			body:   `{"operation":"generate","texts":["a"]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "operation",
		},
		"missing texts": {
			body:   `{"operation":"embed_query"}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts",
		},
		"null texts": {
			body:   `{"operation":"embed_query","texts":null}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts",
		},
		"non-array texts": {
			body:   `{"operation":"embed_query","texts":"hello"}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts",
		},
		"empty texts": {
			body:   `{"operation":"embed_query","texts":[]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts",
		},
		"non-string element in texts": {
			body:   `{"operation":"embed_query","texts":["ok",42]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts[1]",
		},
		"null element in texts": {
			body:   `{"operation":"embed_query","texts":["ok",null]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts[1]",
		},
		"empty string element in texts": {
			body:   `{"operation":"embed_query","texts":["ok",""]}`,
			status: http.StatusUnprocessableEntity,
			code:   apierror.CodeValidationFailed,
			param:  "texts[1]",
		},
		"batch exceeds MaxBatchSize": {
			body:        `{"operation":"embed_document","texts":["a","b","c","d"]}`,
			status:      http.StatusUnprocessableEntity,
			code:        apierror.CodeValidationFailed,
			param:       "texts",
			wantDetails: map[string]any{"max_batch_size": float64(3)},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				t.Error("embedder should not be called on invalid body")
				return provider.EmbeddingResult{}, nil
			}}
			rec := &fakeRecorder{}
			h := newChain(stub, defaultConfig(), rec, nil, nil)
			req := newValidRequest(t.Context(), tc.body)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			env := assertAPIError(t, rr, tc.status, apierror.TypeInvalidRequest, tc.code, false, tc.param)
			for k, want := range tc.wantDetails {
				if got := env.Error.Details[k]; got != want {
					t.Errorf("details[%q] = %#v, want %#v", k, got, want)
				}
			}
			if stub.calls != 0 {
				t.Errorf("embedder calls = %d, want 0", stub.calls)
			}
			if len(rec.all()) != 0 {
				t.Errorf("RecordAttempt calls = %d, want 0", len(rec.all()))
			}
		})
	}
}

func TestEmbeddingsProviderFailures(t *testing.T) {
	cases := map[string]struct {
		fn             func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error)
		wantStatus     int
		wantType       string
		wantCode       string
		wantRetryable  bool
		wantRetryAfter string
		wantErrorCode  string
	}{
		"provider unavailable NotSent": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, &provider.Error{
					Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: "mock",
					Err: errors.New("connection refused"),
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderUnavailable,
			wantRetryable: true,
			wantErrorCode: string(provider.ClassProviderUnavailable),
		},
		"provider unavailable after sent": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, &provider.Error{
					Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: false, Provider: "ollama",
					Err: errors.New("503 loading"),
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderUnavailable,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderUnavailable),
		},
		"retryable provider error maps to 503": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, &provider.Error{
					Class: provider.ClassProviderError, Retryable: true, Provider: "ollama", Status: 500,
					Err: errors.New("internal error"),
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderUnavailable,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderUnavailable),
		},
		"non-retryable provider error maps to 502": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, &provider.Error{
					Class: provider.ClassProviderError, Provider: "ollama", Status: 404,
					Err: errors.New("model not found"),
				}
			},
			wantStatus:    http.StatusBadGateway,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderError,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderError),
		},
		"plain error maps to 502": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, errors.New("unexpected")
			},
			wantStatus:    http.StatusBadGateway,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderError,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderError),
		},
		"wrong vector count from embedder maps to 502": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				// The counts of a result the gateway rejects are not stored.
				return provider.EmbeddingResult{
					Vectors: [][]float64{{1, 2, 3, 4}}, Dimensions: 4, Provider: "mock", Model: "embed",
					Usage: provider.Usage{InputTokens: 9}, UsageSource: provider.UsageFromProvider,
				}, nil
			},
			wantStatus:    http.StatusBadGateway,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderError,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderError),
		},
		"mismatched result Dimensions maps to 502": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{
					Vectors: [][]float64{{1, 2, 3, 4}, {5, 6, 7, 8}}, Dimensions: 8, Provider: "mock", Model: "embed",
				}, nil
			},
			wantStatus:    http.StatusBadGateway,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderError,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderError),
		},
		"mismatched vector length maps to 502": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{
					Vectors: [][]float64{{1, 2, 3, 4}, {5, 6}}, Dimensions: 4, Provider: "mock", Model: "embed",
				}, nil
			},
			wantStatus:    http.StatusBadGateway,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderError,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderError),
		},
		"NaN in vector maps to 502": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{
					Vectors: [][]float64{{1, 2, 3, 4}, {math.NaN(), 6, 7, 8}}, Dimensions: 4, Provider: "mock", Model: "embed",
				}, nil
			},
			wantStatus:    http.StatusBadGateway,
			wantType:      apierror.TypeAPI,
			wantCode:      apierror.CodeProviderError,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassProviderError),
		},
		"rate limited with Retry-After": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, &provider.Error{
					Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: 1500 * time.Millisecond,
					Provider: "ollama", Status: 429, Err: errors.New("busy"),
				}
			},
			wantStatus:     http.StatusTooManyRequests,
			wantType:       apierror.TypeRateLimit,
			wantCode:       apierror.CodeRateLimited,
			wantRetryable:  true,
			wantRetryAfter: "2",
			wantErrorCode:  string(provider.ClassRateLimited),
		},
		"timeout after attempt sent is non-retryable 504": {
			fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{}, &provider.Error{
					Class: provider.ClassTimeout, Retryable: true, Provider: "ollama",
					Err: context.DeadlineExceeded,
				}
			},
			wantStatus:    http.StatusGatewayTimeout,
			wantType:      apierror.TypeTimeout,
			wantCode:      apierror.CodeTimeout,
			wantRetryable: false,
			wantErrorCode: string(provider.ClassTimeout),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &stubEmbedder{fn: tc.fn}
			rec := &fakeRecorder{}
			obs := &fakeObserver{}
			h := newChain(stub, defaultConfig(), rec, obs, nil)

			req := newValidRequest(t.Context(), `{"operation":"embed_document","texts":["a","b"]}`)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			assertAPIError(t, rr, tc.wantStatus, tc.wantType, tc.wantCode, tc.wantRetryable, "")
			if tc.wantRetryAfter != "" {
				if got := rr.Header().Get("Retry-After"); got != tc.wantRetryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
				}
			}
			// No fallback: provider is called exactly once.
			if stub.calls != 1 {
				t.Errorf("embedder calls = %d, want 1 (no fallback)", stub.calls)
			}
			attempts := rec.all()
			if len(attempts) != 1 {
				t.Fatalf("RecordAttempt calls = %d, want 1", len(attempts))
			}
			u, a := attempts[0].usage, attempts[0].audit
			if u.ApplicationID.Valid || u.Outcome != store.OutcomeError || u.ErrorCode != tc.wantErrorCode ||
				u.Operation != internalapi.OperationEmbedDocument || len(a.PromptSHA256) != 32 {
				t.Errorf("recorded usage=%+v audit=%+v", u, a)
			}
			// A failed attempt stores no counts, also when the embedder reported some.
			if u.InputTokens != 0 || u.OutputTokens != 0 || u.CacheWriteTokens != 0 || u.CacheReadTokens != 0 || u.UsageSource != "" {
				t.Errorf("usage row counts = %+v, want zeros and no source", u)
			}
			observed := obs.all()
			if len(observed) != 1 || observed[0].result != tc.wantErrorCode {
				t.Errorf("ObserveAttempt = %+v, want result %q", observed, tc.wantErrorCode)
			}
		})
	}
}

func TestEmbeddingsClientDisconnectRecordsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	stub := &stubEmbedder{fn: func(callCtx context.Context, _ provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
		cancel()
		<-callCtx.Done()
		return provider.EmbeddingResult{}, provider.FromContext(callCtx, "mock")
	}}
	rec := &fakeRecorder{}
	obs := &fakeObserver{}
	h := newChain(stub, defaultConfig(), rec, obs, nil)

	req := newValidRequest(ctx, `{"operation":"embed_query","texts":["hello"]}`)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Body.Len() != 0 {
		t.Errorf("body = %q, want nothing written for disconnected client", rr.Body.String())
	}
	attempts := rec.all()
	if len(attempts) != 1 {
		t.Fatalf("RecordAttempt calls = %d, want 1", len(attempts))
	}
	if attempts[0].ctxErr != nil {
		t.Errorf("RecordAttempt received cancelled context: %v", attempts[0].ctxErr)
	}
	u, a := attempts[0].usage, attempts[0].audit
	if u.ApplicationID.Valid || u.Outcome != store.OutcomeCancelled || u.ErrorCode != string(provider.ClassCancelled) {
		t.Errorf("usage = %+v, want cancelled", u)
	}
	if a.Outcome != store.OutcomeCancelled || a.ErrorCode != string(provider.ClassCancelled) || len(a.PromptSHA256) != 32 {
		t.Errorf("audit = %+v, want cancelled with hash", a)
	}
	observed := obs.all()
	if len(observed) != 1 || observed[0].result != string(provider.ClassCancelled) {
		t.Errorf("ObserveAttempt = %+v, want cancelled", observed)
	}
}

func TestEmbeddingsRecordAttemptFailureLoggedNotFatal(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	rec := &fakeRecorder{err: errors.New("postgres write failed")}
	h := newChain(mock.New(0), defaultConfig(), rec, nil, logger)

	req := newValidRequest(t.Context(), `{"operation":"embed_query","texts":["hello"]}`)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even when RecordAttempt fails", rr.Code)
	}
	if !strings.Contains(logs.String(), `"level":"ERROR"`) || !strings.Contains(logs.String(), "postgres write failed") {
		t.Errorf("expected ERROR log for RecordAttempt failure:\n%s", logs.String())
	}
	if got := len(rec.all()); got != 1 {
		t.Errorf("RecordAttempt calls = %d, want 1", got)
	}
}

func TestEmbeddingsMockErrorModelReturns503(t *testing.T) {
	cfg := defaultConfig()
	cfg.Model = mock.ModelError
	rec := &fakeRecorder{}
	h := newChain(mock.New(0), cfg, rec, nil, nil)

	req := newValidRequest(t.Context(), `{"operation":"embed_query","texts":["hello"]}`)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, "")
	if got := fmt.Sprint(rec.all()[0].usage.Outcome); got != store.OutcomeError {
		t.Errorf("recorded outcome = %q, want error", got)
	}
}
