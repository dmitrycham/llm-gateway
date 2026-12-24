package internalapi_test

import (
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// LGW-89: each operation gets the defaults of its own entry; a temperature of the caller,
// also 0, wins. The contract has no presence_penalty, so that one is always the entry's.
func TestInternalChatModelDefaults(t *testing.T) {
	num := func(v float64) *float64 { return &v }
	entry := func(alias string, temperature, presence float64) catalog.Entry {
		return catalog.Entry{
			Alias: alias, Provider: catalog.ProviderOllama, ProviderModel: alias + "-model",
			Capabilities:       []string{"temperature", "presence_penalty"},
			DefaultTemperature: num(temperature), DefaultPresencePenalty: num(presence),
		}
	}
	condense, generate := entry("small", 0.2, 0.1), entry("large", 0.8, -0.5)
	cases := map[string]struct {
		operation, extra      string
		temperature, presence float64
	}{
		"condense, absent": {"condense", "", 0.2, 0.1},
		"condense, 0":      {"condense", `"temperature":0`, 0, 0.1},
		"condense, 0.7":    {"condense", `"temperature":0.7`, 0.7, 0.1},
		"generate, absent": {"generate", "", 0.8, -0.5},
		"generate, 0":      {"generate", `"temperature":0`, 0, -0.5},
		"generate, 0.7":    {"generate", `"temperature":0.7`, 0.7, -0.5},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &stubChat{}
			h := chatChain(internalapi.NewChat(fixedChatConfig(
				provider.Route{Entry: condense, Adapter: stub},
				provider.Route{Entry: generate, Adapter: stub},
				10*time.Second,
			), &fakeRecorder{}, &fakeObserver{}, slog.New(slog.DiscardHandler)))

			rr := serve(h, newChatRequest(t.Context(), internalChatBody(tc.operation, tc.extra)))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			calls := stub.calls()
			if len(calls) != 1 {
				t.Fatalf("provider calls = %d, want 1", len(calls))
			}
			if got := calls[0].Temperature; !reflect.DeepEqual(got, num(tc.temperature)) {
				t.Errorf("Temperature = %v, want %v", got, tc.temperature)
			}
			if got := calls[0].PresencePenalty; !reflect.DeepEqual(got, num(tc.presence)) {
				t.Errorf("PresencePenalty = %v, want %v", got, tc.presence)
			}
		})
	}
}

// localDefaults gives the "local" model both defaults.
func localDefaults(models []catalog.Entry) {
	temperature, presence := 0.3, -0.4
	models[0].Capabilities = []string{"temperature", "presence_penalty"}
	models[0].DefaultTemperature, models[0].DefaultPresencePenalty = &temperature, &presence
}

// wantLocalDefaults checks that r carries the defaults of localDefaults.
func wantLocalDefaults(t *testing.T, r provider.ChatRequest) {
	t.Helper()
	if r.Temperature == nil || *r.Temperature != 0.3 || r.PresencePenalty == nil || *r.PresencePenalty != -0.4 {
		t.Errorf("request of %s: temperature %v, presence_penalty %v; want 0.3 and -0.4",
			r.Model, r.Temperature, r.PresencePenalty)
	}
}

func wantNoDefaults(t *testing.T, r provider.ChatRequest) {
	t.Helper()
	if r.Temperature != nil || r.PresencePenalty != nil {
		t.Errorf("request of %s: temperature %v, presence_penalty %v; want neither",
			r.Model, r.Temperature, r.PresencePenalty)
	}
}

// LGW-89: a default belongs to one candidate. The fallback gets its own or none, and the
// rule picks the same models as without defaults.
func TestInternalRoutingDefaults(t *testing.T) {
	for _, operation := range []string{"condense", "generate"} {
		t.Run(operation+", fallback to an entry without defaults", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				local, cloud := unavailable(), &stubChat{}
				e := newRoutedEnv(t, "local", catalog.Policy{}, local, cloud, localDefaults)
				rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(operation, "")))
				if rr.Code != http.StatusOK {
					t.Fatalf("status %d; body %s", rr.Code, rr.Body)
				}
				if len(local.calls()) != 3 || len(cloud.calls()) != 1 {
					t.Fatalf("calls local %d, cloud %d; want 3 and 1", len(local.calls()), len(cloud.calls()))
				}
				for _, r := range local.calls() {
					wantLocalDefaults(t, r)
				}
				wantNoDefaults(t, cloud.calls()[0])
			})
		})
	}
	t.Run("fallback to an entry with defaults", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			local, cloud := &stubChat{}, unavailable()
			e := newRoutedEnv(t, "cloud", catalog.Policy{}, local, cloud, localDefaults,
				func(models []catalog.Entry) { models[1].Fallback = "local" })
			if code, _, body := e.generate(t, "hi", ""); code != http.StatusOK {
				t.Fatalf("status %d; body %s", code, body)
			}
			if len(local.calls()) != 1 || len(cloud.calls()) == 0 {
				t.Fatalf("calls local %d, cloud %d; want 1 and at least 1", len(local.calls()), len(cloud.calls()))
			}
			for _, r := range cloud.calls() {
				wantNoDefaults(t, r)
			}
			wantLocalDefaults(t, local.calls()[0])
		})
	})
	t.Run("rule, short request", func(t *testing.T) {
		local, cloud := &stubChat{}, &stubChat{}
		e := newRoutedEnv(t, "auto", catalog.Policy{}, local, cloud, localDefaults)
		if code, _, body := e.generate(t, "hi", ""); code != http.StatusOK {
			t.Fatalf("status %d; body %s", code, body)
		}
		if len(local.calls()) != 1 || len(cloud.calls()) != 0 {
			t.Fatalf("calls local %d, cloud %d; want 1 and 0", len(local.calls()), len(cloud.calls()))
		}
		wantLocalDefaults(t, local.calls()[0])
	})
	t.Run("rule, long request", func(t *testing.T) {
		local, cloud := &stubChat{}, &stubChat{}
		e := newRoutedEnv(t, "auto", catalog.Policy{}, local, cloud, localDefaults)
		// The stub answers as the ollama provider; only the request matters here.
		e.generate(t, strings.Repeat("a", internalThreshold+1), "")
		if len(local.calls()) != 0 || len(cloud.calls()) != 1 {
			t.Fatalf("calls local %d, cloud %d; want 0 and 1", len(local.calls()), len(cloud.calls()))
		}
		wantNoDefaults(t, cloud.calls()[0])
	})
}
