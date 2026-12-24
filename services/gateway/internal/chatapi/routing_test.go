package chatapi_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The routing test catalog: "primary" (local, ollama) falls back to "secondary" (cloud,
// anthropic); "cloud-first" (cloud, no temperature) falls back to "primary"; "solo" is
// local alone; "auto" routes by length between primary and secondary.
const (
	routeThreshold = 40
	primaryModel   = "primary-model"
	secondaryModel = "secondary-model"
	email          = "jane.doe@example.com"
)

// cloudOllamaMax is the catalog default output limit of the "cloud-ollama" entry.
var cloudOllamaMax = 100

type routeSetup struct {
	local, cloud             func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
	localStream, cloudStream *streamScript
	policy                   catalog.Policy
	mode                     pii.Mode // empty means redact
	logs                     io.Writer
	breakers                 *retry.Breakers  // nil means no breaker
	budget                   chatapi.Budgeter // nil means nothing reserves
	// tune changes the models of the test catalog, in the order they are listed.
	tune func(models []catalog.Entry)
}

type routeEnv struct {
	*env
	local, cloud *fakeAdapter
}

func newRouteEnv(t *testing.T, s routeSetup) *routeEnv {
	t.Helper()
	maxOut := 512
	all := []string{"temperature", "stop"}
	cat := catalog.Catalog{
		Models: []catalog.Entry{
			{
				Alias: "primary", Provider: catalog.ProviderOllama, ProviderModel: primaryModel, Capabilities: all,
				ReasoningEffort: "low", Fallback: "secondary",
			},
			{
				Alias: "secondary", Provider: catalog.ProviderAnthropic, ProviderModel: secondaryModel,
				Capabilities: []string{"stop"}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
			},
			{
				Alias: "cloud-first", Provider: catalog.ProviderAnthropic, ProviderModel: "cloud-first-model",
				Capabilities: []string{"stop"}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
				Fallback: "primary",
			},
			{Alias: "solo", Provider: catalog.ProviderOllama, ProviderModel: "solo-model", Capabilities: []string{}},
			// A cloud entry of a provider that has no required output limit of its own: its
			// catalog default must still be sent, because the reservation counts on it.
			{
				Alias: "cloud-ollama", Provider: catalog.ProviderOllama, ProviderModel: "cloud-ollama-model",
				Capabilities: []string{}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &cloudOllamaMax,
			},
		},
		Rules: []catalog.Rule{{Alias: "auto", Local: "primary", Cloud: "secondary"}},
	}
	if s.tune != nil {
		s.tune(cat.Models)
	}
	local := &fakeAdapter{fn: s.local, script: s.localStream}
	cloud := &fakeAdapter{fn: s.cloud, script: s.cloudStream}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderOllama: local, catalog.ProviderAnthropic: cloud,
	})
	if err != nil {
		t.Fatal(err)
	}
	mode := s.mode
	if mode == "" {
		mode = pii.ModeRedact
	}
	p := store.Principal{
		KeyID: uuid.Must(uuid.NewV7()), ApplicationID: uuid.Must(uuid.NewV7()), WorkspaceID: uuid.Must(uuid.NewV7()),
		PIIMode: mode, Policy: s.policy,
	}
	logger := slog.New(slog.DiscardHandler)
	if s.logs != nil {
		logger = slog.New(slog.NewJSONHandler(s.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	usage, obs := &usageRecorder{t: t}, &attemptObserver{}
	ch := chatapi.New(routing.New(cat, reg, routeThreshold), usage, obs, 10*time.Second, logger).
		WithRetry(retrier(s.breakers))
	if s.budget != nil {
		ch = ch.WithBudget(s.budget, budgetDefaults, budgetTTL)
	}
	h := requestid.Middleware(auth.Middleware(keys{p: p}, logger)(ch))
	return &routeEnv{env: &env{h: h, usage: usage, obs: obs, fake: local, principal: p}, local: local, cloud: cloud}
}

// forbidden is an adapter behaviour that fails the test: the model must never be called.
func forbidden(t *testing.T) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
	t.Helper()
	return func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		t.Errorf("model %q was called", req.Model)
		return fakeOK(req)
	}
}

func forbiddenStream(t *testing.T) *streamScript {
	t.Helper()
	return &streamScript{open: func(context.Context) error {
		t.Error("a forbidden model was streamed")
		return fakeStatus(400, "")
	}}
}

func answers(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	return fakeOK(req)
}

func body(alias, content, extra string) string {
	b := `{"model":"` + alias + `","messages":[{"role":"user","content":"` + content + `"}]`
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

var long = strings.Repeat("a", routeThreshold+1)

// AC1: with data_policy local_only no cloud model is called, even when the local one fails.
func TestLocalOnlyNeverReachesCloud(t *testing.T) {
	cases := map[string]struct{ alias, content, extra string }{
		"fallback":            {"primary", "hi", ""},
		"rule, short request": {"auto", "hi", ""},
		"rule, long request":  {"auto", long, ""},
		"stream":              {"primary", "hi", `"stream":true`},
		"long rule stream":    {"auto", long, `"stream":true`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRouteEnv(t, routeSetup{
					policy: catalog.Policy{LocalOnly: true},
					local:  alwaysFail(fakeStatus(503, "")),
					localStream: &streamScript{open: func(context.Context) error {
						return fakeStatus(503, "")
					}},
					cloud: forbidden(t), cloudStream: forbiddenStream(t),
				})
				rec := e.post(t, body(tc.alias, tc.content, tc.extra), nil)
				wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
				wantRows(t, e.env, failed("provider_unavailable"), failed("provider_unavailable"),
					failed("provider_unavailable"))
				audits, _ := e.usage.recordedAudits()
				for _, a := range audits {
					if !a.LocalOnly || a.Locality != catalog.LocalityLocal || a.Model != primaryModel {
						t.Errorf("audit = %+v, want a local_only attempt of the local model", a)
					}
				}
				if len(e.cloud.calls()) != 0 {
					t.Errorf("cloud calls = %d, want 0", len(e.cloud.calls()))
				}
			})
		})
	}
}

// AC2: a model of a provider that is not allowed is never a candidate.
func TestAllowedProviders(t *testing.T) {
	t.Run("nothing left is 404, as for an unknown alias", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			policy: catalog.Policy{AllowedProviders: []string{"anthropic"}},
			local:  forbidden(t), cloud: forbidden(t),
		})
		rec := e.post(t, body("solo", "hi", ""), nil)
		wantError(t, rec, http.StatusNotFound, apierror.TypeInvalidRequest, apierror.CodeModelNotFound, "model", false)
		unknown := e.post(t, body("nope", "hi", ""), nil)
		if got, want := rec.Body.String(), strings.ReplaceAll(unknown.Body.String(), "nope", "solo"); got != want {
			t.Errorf("body = %s, want the unknown-alias reply %s", got, want)
		}
		e.noEvents(t)
	})
	t.Run("local_only on a cloud model without a local one is 404", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			policy: catalog.Policy{LocalOnly: true}, local: forbidden(t), cloud: forbidden(t),
		})
		rec := e.post(t, body("secondary", "hi", ""), nil)
		wantError(t, rec, http.StatusNotFound, apierror.TypeInvalidRequest, apierror.CodeModelNotFound, "model", false)
		e.noEvents(t)
	})
	t.Run("primary excluded: the fallback serves", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			policy: catalog.Policy{AllowedProviders: []string{"anthropic"}},
			local:  forbidden(t), cloud: answers,
		})
		rec := e.post(t, body("primary", "hi", ""), nil)
		got, _ := wantCompletion(t, rec)
		if got.Model != "primary" {
			t.Errorf("reply model = %q, want the requested alias", got.Model)
		}
		u, a := e.oneRecord(t)
		if u.Model != secondaryModel || a.ModelAlias != "primary" || a.Locality != catalog.LocalityCloud || a.LocalOnly {
			t.Errorf("usage %+v, audit %+v", u, a)
		}
	})
}

// AC4, AC8: a non-stream request falls back after the primary's retries, and every attempt
// is recorded with its own model.
func TestFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		const leak = "provider-text-quoting-the-prompt"
		e := newRouteEnv(t, routeSetup{
			logs:  &logs,
			local: alwaysFail(provider.FromStatus(catalog.ProviderOllama, 503, "", leak)),
			cloud: answers,
		})
		rec := e.post(t, body("primary", "hi", ""), nil)
		got, _ := wantCompletion(t, rec)
		if got.Model != "primary" {
			t.Errorf("reply model = %q, want primary", got.Model)
		}
		wantRows(t, e.env, failed("provider_unavailable"), failed("provider_unavailable"),
			failed("provider_unavailable"), succeeded)
		events := e.events(t)
		audits, _ := e.usage.recordedAudits()
		for i, a := range audits {
			wantProvider, wantModel, wantLocality := catalog.ProviderOllama, primaryModel, catalog.LocalityLocal
			if i == 3 {
				wantProvider, wantModel, wantLocality = catalog.ProviderAnthropic, secondaryModel, catalog.LocalityCloud
			}
			if a.ModelAlias != "primary" || a.Provider != wantProvider || a.Model != wantModel ||
				a.Locality != wantLocality || a.LocalOnly {
				t.Errorf("audit %d = %+v", i, a)
			}
			if events[i].PIIRedactions == nil {
				t.Errorf("row %d has no redaction counts although a candidate is cloud", i)
			}
		}
		// Each attempt is sent with its own model's settings.
		for _, r := range e.local.calls() {
			if r.Model != primaryModel || r.ReasoningEffort != "low" || r.DefaultMaxOutputTokens != 0 {
				t.Errorf("local request = %+v", r)
			}
		}
		if r := e.cloud.calls(); len(r) != 1 || r[0].Model != secondaryModel || r[0].ReasoningEffort != "" ||
			r[0].DefaultMaxOutputTokens != 512 {
			t.Errorf("cloud requests = %+v", r)
		}
		if n := len(logsWith(t, &logs, "retrying provider attempt")); n != 2 {
			t.Errorf("retry log lines = %d, want 2", n)
		}
		// The metrics' model label is the candidate's alias, not the requested one.
		var labels []string
		for _, o := range e.obs.attemptCalls() {
			labels = append(labels, o.model)
		}
		if want := []string{"primary", "primary", "primary", "secondary"}; !slices.Equal(labels, want) {
			t.Errorf("metric model labels = %v, want %v", labels, want)
		}
		lines := logsWith(t, &logs, "falling back to the next model")
		if len(lines) != 1 {
			t.Fatalf("fallback log lines = %d, want 1:\n%s", len(lines), logs.String())
		}
		for _, want := range []string{
			`"from_provider":"ollama"`, `"from_model":"primary-model"`,
			`"to_provider":"anthropic"`, `"to_model":"secondary-model"`,
		} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs lack %s", want)
			}
		}
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "falling back") && strings.Contains(line, leak) {
				t.Errorf("fallback line holds the provider's error text: %s", line)
			}
		}
	})
}

func TestNoFallbackAfterFinalError(t *testing.T) {
	e := newRouteEnv(t, routeSetup{local: alwaysFail(fakeStatus(400, "")), cloud: forbidden(t)})
	rec := e.post(t, body("primary", "hi", ""), nil)
	wantError(t, rec, http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, "", false)
	wantRows(t, e.env, failed("provider_error"))
}

// The fallback fails too: the reply is its error, and it is not marked safe to repeat.
func TestFallbackFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			local: alwaysFail(fakeStatus(500, "")),
			cloud: alwaysFail(provider.FromStatus(catalog.ProviderAnthropic, 503, "", "boom")),
		})
		rec := e.post(t, body("primary", "hi", ""), nil)
		wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
		if n := len(e.events(t)); n != 6 {
			t.Errorf("usage rows = %d, want 6", n)
		}
	})
}

func TestStreamFallback(t *testing.T) {
	t.Run("before the first chunk", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{
				localStream: &streamScript{recv: func(context.Context, int) (string, error) {
					return "", fakeStatus(503, "")
				}},
				cloudStream: &streamScript{
					recv: words("from ", "the fallback"),
					res:  provider.ChatResult{FinishReason: provider.FinishStop},
				},
			})
			rec := e.post(t, body("primary", "hi", `"stream":true`), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
			}
			got := recFrames(t, rec, "primary")
			all := strings.Join(got, "\n")
			if !strings.Contains(all, "the fallback") || got[len(got)-1] != "[DONE]" {
				t.Errorf("frames = %q, want one finished stream of the fallback", got)
			}
			if n := strings.Count(rec.Body.String(), `"role":"assistant"`); n != 1 {
				t.Errorf("role chunks = %d, want 1", n)
			}
			wantRows(t, e.env, failed("provider_unavailable"), failed("provider_unavailable"),
				failed("provider_unavailable"), succeeded)
		})
	})
	t.Run("never after a final error", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			localStream: &streamScript{open: func(context.Context) error { return fakeStatus(400, "") }},
			cloud:       forbidden(t), cloudStream: forbiddenStream(t),
		})
		rec := e.post(t, body("primary", "hi", `"stream":true`), nil)
		wantError(t, rec, http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, "", false)
		wantRows(t, e.env, failed("provider_error"))
	})
	t.Run("primary and fallback get the same redacted messages", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{
				localStream: &streamScript{open: func(context.Context) error { return fakeStatus(503, "") }},
				cloudStream: &streamScript{recv: words("ok"), res: provider.ChatResult{FinishReason: provider.FinishStop}},
			})
			rec := e.post(t, body("primary", "mail "+email, `"stream":true`), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
			}
			sent := slices.Concat(e.local.calls(), e.cloud.calls())
			if len(sent) != 4 {
				t.Fatalf("calls = %d, want 4", len(sent))
			}
			for _, r := range sent {
				if got := r.Messages[0].Content; strings.Contains(got, email) || got != sent[0].Messages[0].Content {
					t.Errorf("model %s got %q, want the same redacted text", r.Model, got)
				}
			}
		})
	})
	t.Run("never after the first chunk", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			localStream: &streamScript{recv: wordsThen(func(context.Context) error {
				return fakeStatus(503, "")
			}, "partial")},
			cloud: forbidden(t), cloudStream: forbiddenStream(t),
		})
		rec := e.post(t, body("primary", "hi", `"stream":true`), nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "partial") ||
			strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("status %d, body %s; want a cut stream", rec.Code, rec.Body)
		}
		ev := e.oneEvent(t)
		if ev.Model != primaryModel || ev.Outcome != store.OutcomeError {
			t.Errorf("usage = %+v", ev)
		}
	})
}

// AC4, AC8: an open breaker sends the request to the fallback, and every attempt that called
// a model is recorded exactly once.
func TestFallbackBreaker(t *testing.T) {
	t.Run("the primary's breaker opens during its retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{
				breakers: retry.NewBreakers(2, time.Hour, nil, nil),
				local:    alwaysFail(fakeStatus(503, "")), cloud: answers,
			})
			wantCompletion(t, e.post(t, body("primary", "hi", ""), nil))
			wantRows(t, e.env, failed("provider_unavailable"), failed("provider_unavailable"), succeeded)

			// Now the primary is refused at once: one more row, attempt 1 of the fallback.
			wantCompletion(t, e.post(t, body("primary", "hi", ""), nil))
			events := e.events(t)
			if len(events) != 4 || events[3].Attempt != 1 || events[3].Model != secondaryModel {
				t.Errorf("usage rows = %+v, want a fourth one: attempt 1 of the fallback", events)
			}
			if n := len(e.local.calls()); n != 2 {
				t.Errorf("primary calls = %d, want 2", n)
			}
		})
	})
	t.Run("both open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{
				breakers: retry.NewBreakers(1, time.Hour, nil, nil),
				local:    alwaysFail(fakeStatus(503, "")), cloud: alwaysFail(fakeStatus(503, "")),
			})
			// Both were called once, so a repeat is not marked free.
			rec := e.post(t, body("primary", "hi", ""), nil)
			wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
			// Nothing is called now: no row, and the request is safe to repeat.
			rec = e.post(t, body("primary", "hi", ""), nil)
			wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
			if rows, calls := len(e.events(t)), len(e.local.calls())+len(e.cloud.calls()); rows != 2 || calls != 2 {
				t.Errorf("rows %d, calls %d; want 2 and 2", rows, calls)
			}
		})
	})
}

// The development aliases of the embedded mock catalog, served by the real mock provider.
func TestEmbeddedMockAliases(t *testing.T) {
	for name, extra := range map[string]string{"mock-fallback": "", "mock-fallback stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{retry: retrier(nil)})
				rec := e.post(t, body("mock-fallback", "hi", extra), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
				}
				wantRows(t, e, failed("provider_unavailable"), failed("provider_unavailable"),
					failed("provider_unavailable"), succeeded)
				if events := e.events(t); events[0].Model != "error" || events[3].Model != "echo" {
					t.Errorf("models = %q then %q, want error then echo", events[0].Model, events[3].Model)
				}
			})
		})
	}
	// Both models of the rule are "echo": the audit's locality tells them apart.
	for name, tc := range map[string]struct {
		chars    int
		locality string
	}{
		"mock-auto short": {chars: 2, locality: catalog.LocalityLocal},
		"mock-auto long":  {chars: config.DefaultRoutingThresholdChars + 1, locality: catalog.LocalityCloud},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{})
			wantCompletion(t, e.post(t, body("mock-auto", strings.Repeat("a", tc.chars), ""), nil))
			if _, a := e.oneRecord(t); a.ModelAlias != "mock-auto" || a.Locality != tc.locality {
				t.Errorf("audit alias %q, locality %q; want mock-auto, %q", a.ModelAlias, a.Locality, tc.locality)
			}
		})
	}
}

// AC6: a rule sends a long request to its cloud model and any other to its local one.
func TestRuleRouting(t *testing.T) {
	cases := map[string]struct {
		chars int
		model string
	}{
		"short":            {2, primaryModel},
		"at the threshold": {routeThreshold, primaryModel},
		"one above":        {routeThreshold + 1, secondaryModel},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{local: answers, cloud: answers})
			rec := e.post(t, body("auto", strings.Repeat("a", tc.chars), ""), nil)
			got, _ := wantCompletion(t, rec)
			u, a := e.oneRecord(t)
			if got.Model != "auto" || a.ModelAlias != "auto" || u.Model != tc.model {
				t.Errorf("reply model %q, alias %q, served by %q; want auto served by %q",
					got.Model, a.ModelAlias, u.Model, tc.model)
			}
		})
	}
}

// AC7: any cloud candidate means every attempt gets the same redacted messages.
func TestRoutePII(t *testing.T) {
	content := "mail " + email
	sentBy := func(f *fakeAdapter) []string {
		var out []string
		for _, r := range f.calls() {
			out = append(out, r.Messages[0].Content)
		}
		return out
	}
	t.Run("redact covers a local primary and its fallback", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{local: alwaysFail(fakeStatus(503, "")), cloud: answers})
			wantCompletion(t, e.post(t, body("primary", content, ""), nil))
			sent := slices.Concat(sentBy(e.local), sentBy(e.cloud))
			if len(sent) != 4 {
				t.Fatalf("calls = %d, want 4", len(sent))
			}
			for _, s := range sent {
				if strings.Contains(s, email) || s != sent[0] {
					t.Errorf("sent %q and %q, want the same redacted text", sent[0], s)
				}
			}
		})
	})
	t.Run("block refuses although the primary is local", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{mode: pii.ModeBlock, local: forbidden(t), cloud: forbidden(t)})
		rec := e.post(t, body("primary", content, ""), nil)
		wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodePIIDetected, "messages", false)
		a := e.oneBlocked(t)
		if a.ModelAlias != "primary" || a.Model != secondaryModel || a.Provider != catalog.ProviderAnthropic ||
			a.Locality != catalog.LocalityCloud || a.LocalOnly {
			t.Errorf("blocked audit = %+v, want the first cloud candidate", a)
		}
	})
	for name, s := range map[string]routeSetup{
		"local_only removes the cloud candidate": {mode: pii.ModeBlock, policy: catalog.Policy{LocalOnly: true}},
		"provider list removes it": {
			mode: pii.ModeRedact, policy: catalog.Policy{AllowedProviders: []string{"ollama"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s.local, s.cloud = answers, forbidden(t)
			e := newRouteEnv(t, s)
			wantCompletion(t, e.post(t, body("primary", content, ""), nil))
			u, a := e.oneRecord(t)
			if got := sentBy(e.local); len(got) != 1 || got[0] != content {
				t.Errorf("sent %q, want the text unchanged", got)
			}
			if u.PIIRedactions != nil || a.LocalOnly != s.policy.LocalOnly {
				t.Errorf("redactions %v, local_only %v", u.PIIRedactions, a.LocalOnly)
			}
		})
	}
	t.Run("a capability filter that removes the cloud model removes redaction", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{mode: pii.ModeBlock, local: answers, cloud: forbidden(t)})
		wantCompletion(t, e.post(t, body("primary", content, `"temperature":0.5`), nil))
		if got := sentBy(e.local); len(got) != 1 || got[0] != content {
			t.Errorf("sent %q, want the text unchanged", got)
		}
	})
}

// ADR-013: candidates that do not support a set field are skipped, never sent without it.
func TestRouteCapabilities(t *testing.T) {
	t.Run("only the supporting candidate is called", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{local: answers, cloud: forbidden(t)})
		got, _ := wantCompletion(t, e.post(t, body("cloud-first", "hi", `"temperature":0.5`), nil))
		calls := e.local.calls()
		if got.Model != "cloud-first" || len(calls) != 1 || calls[0].Temperature == nil {
			t.Errorf("model %q, local calls %+v", got.Model, calls)
		}
	})
	t.Run("none supports it", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{local: forbidden(t), cloud: forbidden(t)})
		rec := e.post(t, body("primary", "hi", `"seed":1`), nil)
		wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter,
			"seed", false)
		if !strings.Contains(rec.Body.String(), "primary") {
			t.Errorf("body = %s, want it to name the requested alias", rec.Body)
		}
		e.noEvents(t)
	})
}
