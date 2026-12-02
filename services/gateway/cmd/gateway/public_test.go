package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// fakeKeys knows one key hash; err fails every lookup.
type fakeKeys struct {
	hash []byte
	err  error
}

func (f fakeKeys) LookupKey(_ context.Context, keyHash []byte) (store.Principal, error) {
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

func TestPublicHandler(t *testing.T) {
	key, _, hash := apikey.Generate()
	const callerID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	cases := map[string]struct {
		keys          fakeKeys
		authorization string
		requestID     string
		wantStatus    int
		wantCode      string // "" for a non-JSON body
	}{
		"no key": {
			keys: fakeKeys{hash: hash}, wantStatus: http.StatusUnauthorized, wantCode: "unauthenticated",
		},
		"unknown key": {
			keys: fakeKeys{hash: hash}, authorization: "Bearer lgw_unknown", wantStatus: http.StatusUnauthorized,
			wantCode: "unauthenticated",
		},
		"valid key, no route yet": {
			keys: fakeKeys{hash: hash}, authorization: "Bearer " + key, wantStatus: http.StatusNotFound,
		},
		"valid key keeps the caller's request ID": {
			keys: fakeKeys{hash: hash}, authorization: "Bearer " + key, requestID: callerID,
			wantStatus: http.StatusNotFound,
		},
		"lookup fails": {
			keys: fakeKeys{err: errors.New("db down")}, authorization: "Bearer " + key,
			wantStatus: http.StatusServiceUnavailable, wantCode: "dependency_unavailable",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := publicHandler(tc.keys, slog.New(slog.DiscardHandler))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", http.NoBody)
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
