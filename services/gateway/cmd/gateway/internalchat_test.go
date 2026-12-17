package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// customCatalog writes a catalog whose only alias is custom-chat and returns its path.
func customCatalog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.json")
	data := `{"models":[{"alias":"custom-chat","provider":"mock","provider_model":"echo","capabilities":[]}]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// An alias that is not in the catalog stops the gateway before it listens, and the error
// names the variable to fix.
func TestRunRejectsUnknownInternalChatModel(t *testing.T) {
	const condenseVar, generateVar = "GATEWAY_CONDENSE_MODEL", "GATEWAY_GENERATE_MODEL"
	custom := customCatalog(t)
	cases := map[string]struct {
		env     map[string]string
		want    []string // substrings of the error
		wantNot []string
	}{
		"unknown condense model": {
			env:  map[string]string{"LLM_PROVIDER": "mock", condenseVar: "no-such-model"},
			want: []string{condenseVar, "no-such-model"}, wantNot: []string{generateVar},
		},
		"unknown generate model": {
			env:  map[string]string{"LLM_PROVIDER": "mock", generateVar: "no-such-model"},
			want: []string{generateVar, "no-such-model"}, wantNot: []string{condenseVar},
		},
		"provider model instead of an alias": {
			env:  map[string]string{"LLM_PROVIDER": "mock", generateVar: "echo"},
			want: []string{generateVar, "echo"}, wantNot: []string{condenseVar},
		},
		"custom catalog without default-chat": {
			env:  map[string]string{"GATEWAY_MODEL_CATALOG": custom},
			want: []string{condenseVar, generateVar, "default-chat"},
		},
		"custom catalog with only one variable set": {
			env:  map[string]string{"GATEWAY_MODEL_CATALOG": custom, condenseVar: "custom-chat"},
			want: []string{generateVar, "default-chat"}, wantNot: []string{condenseVar},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			listen := func(context.Context, string) (net.Listener, error) {
				t.Error("run listened despite an unknown model")
				return nil, errors.New("listen must not be called")
			}
			err := run(func(k string) string { return tc.env[k] }, slog.New(slog.DiscardHandler), listen)
			if err == nil {
				t.Fatal("run() = nil, want an error")
			}
			for _, s := range tc.want {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("run() = %v, want it to contain %q", err, s)
				}
			}
			for _, s := range tc.wantNot {
				if strings.Contains(err.Error(), s) {
					t.Errorf("run() = %v, want it not to blame %s", err, s)
				}
			}
		})
	}
}

// With known aliases run gets as far as listening and logs both aliases once.
func TestRunAcceptsInternalChatModels(t *testing.T) {
	cases := map[string]struct {
		env                map[string]string
		condense, generate string
	}{
		"defaults, mock":   {map[string]string{"LLM_PROVIDER": "mock"}, "default-chat", "default-chat"},
		"defaults, ollama": {map[string]string{"LLM_PROVIDER": "ollama"}, "default-chat", "default-chat"},
		"different aliases": {
			map[string]string{"LLM_PROVIDER": "mock", "GATEWAY_GENERATE_MODEL": "mock-cloud"}, "default-chat", "mock-cloud",
		},
		"custom catalog": {
			map[string]string{
				"GATEWAY_MODEL_CATALOG": customCatalog(t), "GATEWAY_CONDENSE_MODEL": "custom-chat",
				"GATEWAY_GENERATE_MODEL": "custom-chat",
			},
			"custom-chat", "custom-chat",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			errBoom := errors.New("boom")
			listen := func(context.Context, string) (net.Listener, error) { return nil, errBoom }
			err := run(func(k string) string { return tc.env[k] }, slog.New(slog.NewJSONHandler(&logs, nil)), listen)
			if !errors.Is(err, errBoom) {
				t.Fatalf("run() = %v, want the listen error", err)
			}
			want := `"condense_model":"` + tc.condense + `","generate_model":"` + tc.generate + `"`
			if strings.Count(logs.String(), want) != 1 {
				t.Errorf("want one log line with %s:\n%s", want, logs.String())
			}
		})
	}
}

const internalChatTestToken = "internal-chat-test-token"

// internalChatRoutes is the route map of run with the mock provider: condense on
// default-chat and generate on mock-cloud.
func internalChatRoutes(t *testing.T, usage internalapi.AttemptRecorder, m *metrics.Metrics) map[string]http.Handler {
	t.Helper()
	cat, err := catalog.Load(catalog.ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{catalog.ProviderMock: mock.New(0)})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := internalChatConfig(config.Config{
		CondenseModel: "default-chat", GenerateModel: "mock-cloud", MaxDeadline: 10 * time.Second,
		RoutingThresholdChars: config.DefaultRoutingThresholdChars,
	}, routing.New(cat, reg, config.DefaultRoutingThresholdChars))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	return map[string]http.Handler{
		embeddingsRoute: internalapi.NewEmbeddings(mock.New(0), internalapi.EmbeddingConfig{
			ProviderName: catalog.ProviderMock, Model: "embed", Dimensions: 8, MaxBatchSize: 64, MaxDeadline: 10 * time.Second,
		}, usage, m, logger),
		internalChatRoute: internalapi.NewChat(cfg, usage, m, logger),
	}
}

// postInternalChat sends one valid request for operation; authorization "" sends none.
func postInternalChat(t *testing.T, h http.Handler, operation, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	const workspaceID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/v1/chat/completions",
		strings.NewReader(`{"operation":"`+operation+`","messages":[{"role":"user","content":"hi"}],"max_output_tokens":64}`))
	req.Header.Set(internalapi.WorkspaceIDHeader, workspaceID)
	req.Header.Set(requestid.Header, "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b")
	req.Header.Set(internalapi.DeadlineHeader, "5000")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// wantErrorCode checks the status, the error code and the retry flag of an error reply.
func wantErrorCode(t *testing.T, rec *httptest.ResponseRecorder, status int, code string, retryable bool) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
	var body struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if body.Error.Code != code || body.Error.Retryable != retryable {
		t.Errorf("error = %+v, want code %q, retryable %v", body.Error, code, retryable)
	}
}

func TestInternalChatRouteNeedsServiceToken(t *testing.T) {
	cases := map[string]struct {
		configured    string
		authorization string
	}{
		"missing token":       {internalChatTestToken, ""},
		"wrong token":         {internalChatTestToken, "Bearer wrong-token"},
		"no token configured": {"", "Bearer " + internalChatTestToken},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			usage := make(usageCh, 1)
			m := metrics.New()
			h := internalHandlerWithAPI(func(context.Context) bool { return true }, internalChatRoutes(t, usage, m),
				tc.configured, m, func() bool { return false })
			wantErrorCode(t, postInternalChat(t, h, "generate", tc.authorization),
				http.StatusUnauthorized, apierror.CodeUnauthenticated, false)
			if len(usage) != 0 {
				t.Error("an unauthenticated request was recorded as an attempt")
			}
		})
	}
}

// Both operations work through the production chain, next to embeddings, and the request
// and the attempt are counted under the route's own label and the model alias.
func TestInternalChatRouteAndMetrics(t *testing.T) {
	usage := make(usageCh, 2)
	m := metrics.New()
	h := internalHandlerWithAPI(func(context.Context) bool { return true }, internalChatRoutes(t, usage, m),
		internalChatTestToken, m, func() bool { return false })

	for _, op := range []string{"condense", "generate"} {
		rec := postInternalChat(t, h, op, "Bearer "+internalChatTestToken)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"Mock answer: hi"`) {
			t.Fatalf("%s = %d %s, want 200 with the mock answer", op, rec.Code, rec.Body)
		}
		if ev := <-usage; ev.Operation != op || ev.ApplicationID.Valid || ev.Outcome != store.OutcomeSuccess {
			t.Errorf("%s usage event = %+v", op, ev)
		}
	}
	if rec := postInternalChat(t, h, "generate", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status without a token = %d, want 401", rec.Code)
	}

	lines := metricsEnv{internal: h}.scrapeLines(t)
	const route = `route="POST /internal/v1/chat/completions"`
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="200",stream="false"}`, "2")
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="401",stream="false"}`, "1")
	wantSample(t, lines, `gateway_upstream_attempts_total{adapter="mock",model="default-chat",result="success"}`, "1")
	wantSample(t, lines, `gateway_upstream_attempts_total{adapter="mock",model="mock-cloud",result="success"}`, "1")
	for _, l := range lines {
		if strings.HasPrefix(l, "gateway_http_requests_total{") && strings.Contains(l, metrics.RouteUnmatched) {
			t.Errorf("the route was counted as unmatched: %s", l)
		}
	}
}

// Once the public drain has started, a new call gets a retryable 503 and reaches no
// provider; a missing token is still 401.
func TestInternalChatRouteWhileDraining(t *testing.T) {
	usage := make(usageCh, 1)
	m := metrics.New()
	draining := func() bool { return true }
	h := internalHandlerWithDrain(func(context.Context) bool { return true }, internalChatRoutes(t, usage, m),
		internalChatTestToken, m, draining, draining)

	rec := postInternalChat(t, h, "generate", "Bearer "+internalChatTestToken)
	wantErrorCode(t, rec, http.StatusServiceUnavailable, apierror.CodeProviderUnavailable, true)
	if got := rec.Header().Get(apierror.ShouldRetryHeader); got != "true" {
		t.Errorf("%s = %q, want true", apierror.ShouldRetryHeader, got)
	}
	wantErrorCode(t, postInternalChat(t, h, "generate", ""), http.StatusUnauthorized, apierror.CodeUnauthenticated, false)
	if len(usage) != 0 {
		t.Error("a request refused while draining was recorded as an attempt")
	}
}

// An empty route map serves no /internal/v1/* at all, with or without a token.
func TestInternalHandlerWithoutRoutes(t *testing.T) {
	h := internalHandlerWithAPI(func(context.Context) bool { return true }, map[string]http.Handler{},
		internalChatTestToken, metrics.New(), func() bool { return false })
	if rec := postInternalChat(t, h, "generate", "Bearer "+internalChatTestToken); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404; body %s", rec.Code, rec.Body)
	}
}
