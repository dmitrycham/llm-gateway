package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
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
			h := publicHandler(tc.keys, chat, slog.New(slog.DiscardHandler))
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

// nopUsage accepts every usage event.
type nopUsage struct{}

func (nopUsage) InsertUsageEvent(context.Context, store.UsageEvent) (uuid.UUID, error) {
	return uuid.Must(uuid.NewV7()), nil
}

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
				h := publicHandler(fakeKeys{hash: hash, delay: 150 * time.Millisecond},
					chatapi.New(reg, nopUsage{}, 10*time.Second, logger), logger)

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
