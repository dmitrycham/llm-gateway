package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

func TestInternalHandlerWithAPIAuthAndRoutes(t *testing.T) {
	const (
		serviceToken = "internal-test-token"
		workspaceID  = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
		reqID        = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b"
	)

	newHandler := func(token string, usage internalapi.AttemptRecorder) http.Handler {
		m := metrics.New()
		logger := slog.New(slog.DiscardHandler)
		emb := internalapi.NewEmbeddings(mock.New(0), internalapi.EmbeddingConfig{
			ProviderName: catalog.ProviderMock,
			Model:        "embed",
			Dimensions:   8,
			MaxBatchSize: 64,
			MaxDeadline:  10 * time.Second,
		}, usage, m, logger)
		return internalHandlerWithAPI(func(context.Context) bool { return true },
			map[string]http.Handler{embeddingsRoute: emb}, token, m, func() bool { return false })
	}

	t.Run("probes and metrics work without a token", func(t *testing.T) {
		h := newHandler(serviceToken, nopUsage{})
		for _, path := range []string{"/internal/health/live", "/internal/health/ready", "/metrics"} {
			t.Run(path, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("GET %s = %d, want 200; body %s", path, rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("embeddings rejects missing, wrong, or unconfigured service token", func(t *testing.T) {
		cases := map[string]struct {
			configuredToken string
			authHeader      string
		}{
			"missing token":    {configuredToken: serviceToken, authHeader: ""},
			"wrong token":      {configuredToken: serviceToken, authHeader: "Bearer wrong-token"},
			"empty configured": {configuredToken: "", authHeader: "Bearer " + serviceToken},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				h := newHandler(tc.configuredToken, nopUsage{})
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/v1/embeddings",
					strings.NewReader(`{"operation":"embed_query","texts":["hello"]}`))
				req.Header.Set(internalapi.WorkspaceIDHeader, workspaceID)
				req.Header.Set(requestid.Header, reqID)
				req.Header.Set(internalapi.DeadlineHeader, "5000")
				if tc.authHeader != "" {
					req.Header.Set("Authorization", tc.authHeader)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body.String())
				}
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Errorf("WWW-Authenticate = %q, want Bearer", got)
				}
				if got := rec.Header().Get(apierror.ShouldRetryHeader); got != "false" {
					t.Errorf("%s = %q, want false", apierror.ShouldRetryHeader, got)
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
				if body.Error.Code != apierror.CodeUnauthenticated || body.RequestID != reqID {
					t.Errorf("body = %+v, want code=unauthenticated request_id=%q", body, reqID)
				}
			})
		}
	})

	t.Run("embeddings succeeds with valid service token", func(t *testing.T) {
		usage := make(usageCh, 1)
		h := newHandler(serviceToken, usage)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/v1/embeddings",
			strings.NewReader(`{"operation":"embed_query","texts":["first","second"]}`))
		req.Header.Set("Authorization", "Bearer "+serviceToken)
		req.Header.Set(internalapi.WorkspaceIDHeader, workspaceID)
		req.Header.Set(requestid.Header, reqID)
		req.Header.Set(internalapi.DeadlineHeader, "5000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Vectors    [][]float64 `json:"vectors"`
			Dimensions int         `json:"dimensions"`
			RequestID  string      `json:"request_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(body.Vectors) != 2 || len(body.Vectors[0]) != 8 || len(body.Vectors[1]) != 8 || body.Dimensions != 8 {
			t.Errorf("unexpected embedding response: %+v", body)
		}
		if body.RequestID != reqID {
			t.Errorf("request_id = %q, want %q", body.RequestID, reqID)
		}
		ev := <-usage
		if ev.ApplicationID.Valid || ev.Operation != internalapi.OperationEmbedQuery || ev.Outcome != store.OutcomeSuccess {
			t.Errorf("usage event = %+v", ev)
		}
	})
}
