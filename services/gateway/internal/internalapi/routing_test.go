package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
)

const internalThreshold = 40

// routedEnv is the internal chat over the real router: "local" (ollama) falls back to
// "cloud" (anthropic), and the rule "auto" picks between them by length.
type routedEnv struct {
	*chatEnv
	local, cloud *stubChat
}

// Each tune changes the models, "local" first, before the router is built.
func newRoutedEnv(t *testing.T, alias string, policy catalog.Policy, local, cloud *stubChat,
	tune ...func(models []catalog.Entry),
) *routedEnv {
	t.Helper()
	maxOut := 512
	cat := catalog.Catalog{
		Models: []catalog.Entry{
			{
				Alias: "local", Provider: catalog.ProviderOllama, ProviderModel: "local-model",
				Capabilities: []string{"temperature"}, ReasoningEffort: "low", Fallback: "cloud",
			},
			{
				Alias: "cloud", Provider: catalog.ProviderAnthropic, ProviderModel: "cloud-model",
				Capabilities: []string{}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
			},
		},
		Rules: []catalog.Rule{{Alias: "auto", Local: "local", Cloud: "cloud"}},
	}
	for _, f := range tune {
		f(cat.Models)
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderOllama: local, catalog.ProviderAnthropic: cloud,
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &chatEnv{rec: &fakeRecorder{}, obs: &fakeObserver{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.h = chatChain(internalapi.NewChat(internalapi.ChatConfig{
		Router: routing.New(cat, reg, internalThreshold), Policy: policy,
		CondenseModel: alias, GenerateModel: alias, MaxDeadline: 10 * time.Second,
	}, e.rec, e.obs, logger).WithRetry(retrier(nil)))
	return &routedEnv{chatEnv: e, local: local, cloud: cloud}
}

func (e *routedEnv) generate(t *testing.T, content, extra string) (int, map[string]any, string) {
	t.Helper()
	b := `{"operation":"generate","max_output_tokens":64,"messages":[{"role":"user","content":"` + content + `"}]`
	if extra != "" {
		b += "," + extra
	}
	rr := serve(e.h, newChatRequest(t.Context(), b+"}"))
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q: %v", rr.Body, err)
	}
	return rr.Code, out, rr.Body.String()
}

func unavailable() *stubChat {
	return &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, serverError("boom")
	}}
}

// AC1: with GATEWAY_INTERNAL_LOCAL_ONLY no cloud model is called, even on failure.
func TestInternalLocalOnly(t *testing.T) {
	for name, content := range map[string]string{"short": "hi", "long": strings.Repeat("a", internalThreshold+1)} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRoutedEnv(t, "auto", catalog.Policy{LocalOnly: true}, unavailable(), &stubChat{})
				const mail = "jane.doe@example.com"
				content := content + " " + mail
				code, _, body := e.generate(t, content, "")
				if code != http.StatusServiceUnavailable {
					t.Errorf("status = %d; body %s", code, body)
				}
				if len(e.local.calls()) != 3 || len(e.cloud.calls()) != 0 {
					t.Errorf("calls local %d, cloud %d; want 3 and 0", len(e.local.calls()), len(e.cloud.calls()))
				}
				for _, a := range e.rec.all() {
					if !a.audit.LocalOnly || a.audit.ModelAlias != "auto" || a.usage.PIIRedactions != nil {
						t.Errorf("row = %+v", a)
					}
				}
				// No cloud candidate is left, so nothing is redacted.
				for _, c := range e.local.calls() {
					if c.Messages[0].Content != content {
						t.Errorf("sent %q, want the text unchanged", c.Messages[0].Content)
					}
				}
			})
		})
	}
}

func TestInternalRouting(t *testing.T) {
	const mail = "jane.doe@example.com"
	cases := map[string]struct {
		content, model, provider string
		redacted                 bool
	}{
		// A short request is served locally, and still redacted: the fallback is cloud.
		"short": {"mail " + mail, "local-model", "ollama", true},
		"long":  {strings.Repeat("a", internalThreshold) + " " + mail, "cloud-model", "anthropic", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			local, cloud := &stubChat{}, &stubChat{}
			// The stub reports the ollama provider whatever it serves; name it by the model.
			cloud.fn = func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{
					Content: "c", Provider: "anthropic", Model: req.Model, FinishReason: provider.FinishStop,
				}, nil
			}
			e := newRoutedEnv(t, "auto", catalog.Policy{}, local, cloud)
			code, out, body := e.generate(t, tc.content, "")
			if code != http.StatusOK || out["model"] != tc.model || out["provider"] != tc.provider {
				t.Fatalf("status %d; body %s; want %s of %s", code, body, tc.model, tc.provider)
			}
			calls := append(local.calls(), cloud.calls()...)
			if len(calls) != 1 || strings.Contains(calls[0].Messages[0].Content, mail) == tc.redacted {
				t.Errorf("calls = %+v, want one redacted call", calls)
			}
			rows := e.rec.all()
			if len(rows) != 1 || rows[0].audit.ModelAlias != "auto" || rows[0].usage.Model != tc.model ||
				rows[0].usage.PIIRedactions == nil || rows[0].audit.LocalOnly {
				t.Errorf("rows = %+v", rows)
			}
		})
	}
}

func TestInternalFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{
				Content: "c", Provider: "anthropic", Model: req.Model, FinishReason: provider.FinishStop,
			}, nil
		}}
		e := newRoutedEnv(t, "local", catalog.Policy{}, unavailable(), cloud)
		code, out, body := e.generate(t, "mail jane.doe@example.com", "")
		if code != http.StatusOK || out["model"] != "cloud-model" || out["provider"] != "anthropic" {
			t.Fatalf("status %d; body %s", code, body)
		}
		rows := e.rec.all()
		if len(rows) != 4 {
			t.Fatalf("rows = %d, want 4", len(rows))
		}
		for i, r := range rows {
			model, locality := "local-model", catalog.LocalityLocal
			if i == 3 {
				model, locality = "cloud-model", catalog.LocalityCloud
			}
			if int(r.usage.Attempt) != i+1 || r.usage.Model != model || r.audit.Model != model ||
				r.audit.Locality != locality || r.audit.ModelAlias != "local" {
				t.Errorf("row %d = %+v", i, r)
			}
		}
		calls := append(e.local.calls(), cloud.calls()...)
		for _, c := range calls {
			if c.Messages[0].Content != calls[0].Messages[0].Content || strings.Contains(c.Messages[0].Content, "@example") {
				t.Errorf("sent %q, want the same redacted text on every attempt", c.Messages[0].Content)
			}
		}
		if c := cloud.calls()[0]; c.DefaultMaxOutputTokens != 512 || c.ReasoningEffort != "" {
			t.Errorf("cloud request = %+v, want the cloud model's settings", c)
		}
		if !strings.Contains(e.logs.String(), `"msg":"falling back to the next model"`) {
			t.Errorf("no fallback log:\n%s", e.logs)
		}
	})
}

// AC2: GATEWAY_INTERNAL_ALLOWED_PROVIDERS removes the primary, and the fallback serves.
func TestInternalAllowedProviders(t *testing.T) {
	cloud := &stubChat{}
	e := newRoutedEnv(t, "local", catalog.Policy{AllowedProviders: []string{"anthropic"}}, &stubChat{}, cloud)
	code, out, body := e.generate(t, "hi", "")
	if code != http.StatusOK || out["model"] != "cloud-model" {
		t.Fatalf("status %d; body %s", code, body)
	}
	if len(e.local.calls()) != 0 || len(cloud.calls()) != 1 {
		t.Errorf("calls local %d, cloud %d; want 0 and 1", len(e.local.calls()), len(cloud.calls()))
	}
	if rows := e.rec.all(); len(rows) != 1 || rows[0].usage.Attempt != 1 || rows[0].audit.Model != "cloud-model" {
		t.Errorf("rows = %+v", rows)
	}
}

// AC4: a final provider error is returned; the fallback is not called.
func TestInternalNoFallbackAfterFinalError(t *testing.T) {
	local := &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, provider.FromStatus(catalog.ProviderOllama, http.StatusBadRequest, "", "no")
	}}
	e := newRoutedEnv(t, "local", catalog.Policy{}, local, &stubChat{})
	code, _, body := e.generate(t, "hi", "")
	if code != http.StatusBadGateway {
		t.Errorf("status = %d; body %s", code, body)
	}
	if len(e.cloud.calls()) != 0 || len(e.rec.all()) != 1 {
		t.Errorf("cloud calls %d, rows %d; want 0 and 1", len(e.cloud.calls()), len(e.rec.all()))
	}
}

// A set temperature keeps only the candidates that support it.
func TestInternalRoutingTemperature(t *testing.T) {
	t.Run("long request skips the cloud model", func(t *testing.T) {
		cloud := &stubChat{}
		e := newRoutedEnv(t, "auto", catalog.Policy{}, &stubChat{}, cloud)
		code, _, body := e.generate(t, strings.Repeat("a", internalThreshold+1), `"temperature":0.5`)
		if code != http.StatusOK || len(e.local.calls()) != 1 || len(cloud.calls()) != 0 {
			t.Fatalf("status %d, local %d, cloud %d; body %s", code, len(e.local.calls()), len(cloud.calls()), body)
		}
		if rows := e.rec.all(); len(rows) != 1 || rows[0].usage.PIIRedactions != nil {
			t.Errorf("rows = %+v, want one local row without redaction", rows)
		}
	})
	t.Run("no candidate supports it", func(t *testing.T) {
		e := newRoutedEnv(t, "cloud", catalog.Policy{AllowedProviders: []string{"anthropic"}}, &stubChat{}, &stubChat{})
		// cloud has no fallback.
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", `"temperature":0.5`)))
		assertAPIError(t, rr, http.StatusUnprocessableEntity, apierror.TypeInvalidRequest,
			apierror.CodeValidationFailed, false, "temperature")
		if len(e.cloud.calls()) != 0 || len(e.rec.all()) != 0 {
			t.Error("an attempt was made")
		}
	})
}

// Startup rules this out; if it happens anyway, nothing is called and the caller is told
// not to repeat the request.
func TestInternalRoutingError(t *testing.T) {
	for name, alias := range map[string]string{"unknown alias": "nope", "nothing allowed": "cloud"} {
		t.Run(name, func(t *testing.T) {
			e := newRoutedEnv(t, alias, catalog.Policy{LocalOnly: true}, &stubChat{}, &stubChat{})
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
			assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI,
				apierror.CodeProviderUnavailable, false, "")
			if len(e.local.calls())+len(e.cloud.calls())+len(e.rec.all()) != 0 {
				t.Error("an attempt was made")
			}
		})
	}
}

// AC5: embeddings have one model and only retry it.
func TestEmbeddingsNeverFallBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{}, serverError("boom")
		}}
		rec := &fakeRecorder{}
		rr := serve(newRetryEmbedChain(stub, rec, retrier(nil)), newValidRequest(t.Context(), embedBody))
		assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI,
			apierror.CodeProviderUnavailable, false, "")
		if stub.calls != 3 || stub.lastReq.Model != "embed" || len(rec.all()) != 3 {
			t.Errorf("calls %d, model %q, rows %d; want 3 calls of embed", stub.calls, stub.lastReq.Model, len(rec.all()))
		}
	})
}
