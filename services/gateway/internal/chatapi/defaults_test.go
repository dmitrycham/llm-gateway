package chatapi_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// The defaults of the "primary" entry in the tests of the model settings. They differ, so
// that one cannot pass for the other.
const (
	defaultTemperature = 0.3
	defaultPresence    = -0.4
)

// Indexes of newRouteEnv's models.
const (
	primaryIndex   = 0
	secondaryIndex = 1
)

func num(v float64) *float64 { return &v }

// withDefaults gives the "primary" entry both defaults.
func withDefaults(models []catalog.Entry) {
	p := &models[primaryIndex]
	p.Capabilities = []string{"temperature", "stop", "presence_penalty"}
	p.DefaultTemperature, p.DefaultPresencePenalty = num(defaultTemperature), num(defaultPresence)
}

// wantSampling checks the two fields of a provider request; nil means not sent.
func wantSampling(t *testing.T, r provider.ChatRequest, temperature, presence *float64) {
	t.Helper()
	for _, f := range []struct {
		name      string
		got, want *float64
	}{{"temperature", r.Temperature, temperature}, {"presence_penalty", r.PresencePenalty, presence}} {
		switch {
		case f.want == nil && f.got != nil:
			t.Errorf("%s of %s = %v, want it not sent", f.name, r.Model, *f.got)
		case f.want != nil && f.got == nil:
			t.Errorf("%s of %s is not sent, want %v", f.name, r.Model, *f.want)
		case f.want != nil && *f.got != *f.want:
			t.Errorf("%s of %s = %v, want %v", f.name, r.Model, *f.got, *f.want)
		}
	}
}

// LGW-89: the entry's default fills only a field that the client leaves out or sends as
// null; a value of the client, also 0, reaches the adapter unchanged.
func TestModelDefaults(t *testing.T) {
	cases := map[string]struct {
		extra                 string
		temperature, presence float64
	}{
		"absent": {"", defaultTemperature, defaultPresence},
		"null":   {`"temperature":null,"presence_penalty":null`, defaultTemperature, defaultPresence},
		"zero":   {`"temperature":0,"presence_penalty":0`, 0, 0},
		"set":    {`"temperature":0.7,"presence_penalty":0.7`, 0.7, 0.7},
		"only the temperature set": {
			`"temperature":0.7`, 0.7, defaultPresence,
		},
		"only the presence penalty set": {
			`"presence_penalty":0.7`, defaultTemperature, 0.7,
		},
	}
	for name, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stream %t", name, stream), func(t *testing.T) {
				e := newRouteEnv(t, routeSetup{
					tune: withDefaults, local: answers,
					localStream: &streamScript{recv: words("a"), res: stopped},
				})
				extra := tc.extra
				if stream {
					extra = strings.TrimPrefix(extra+`,"stream":true`, ",")
				}
				rec := e.post(t, body("primary", "hi", extra), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
				}
				calls := e.local.calls()
				if len(calls) != 1 {
					t.Fatalf("adapter calls = %d, want 1", len(calls))
				}
				wantSampling(t, calls[0], num(tc.temperature), num(tc.presence))
				if r := calls[0]; r.TopP != nil || r.FrequencyPenalty != nil || r.Seed != nil {
					t.Errorf("adapter request = %+v, want the other optional fields unset", r)
				}
			})
		}
	}
}

// LGW-89: a value of one request does not stay in the entry for the next one.
func TestModelDefaultsAfterAnOverride(t *testing.T) {
	e := newRouteEnv(t, routeSetup{tune: withDefaults, local: answers})
	for _, extra := range []string{"", `"temperature":0.7,"presence_penalty":0.7`, ""} {
		wantCompletion(t, e.post(t, body("primary", "hi", extra), nil))
	}
	calls := e.local.calls()
	if len(calls) != 3 {
		t.Fatalf("adapter calls = %d, want 3", len(calls))
	}
	wantSampling(t, calls[0], num(defaultTemperature), num(defaultPresence))
	wantSampling(t, calls[1], num(0.7), num(0.7))
	wantSampling(t, calls[2], num(defaultTemperature), num(defaultPresence))
}

// LGW-89: an entry without defaults behaves as before.
func TestNoModelDefaults(t *testing.T) {
	e := newEnv(t, setup{})
	wantCompletion(t, e.post(t, chatBody(aliasFake, ""), nil))
	calls := e.fake.calls()
	if len(calls) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(calls))
	}
	wantSampling(t, calls[0], nil, nil)
}

// LGW-89: a fallback to an entry without defaults gets none, although the first
// candidate had them. The missing capability does not remove it either.
func TestFallbackDoesNotInheritDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{tune: withDefaults, local: alwaysFail(fakeStatus(503, "")), cloud: answers})
		wantCompletion(t, e.post(t, body("primary", "hi", ""), nil))
		local, cloud := e.local.calls(), e.cloud.calls()
		if len(local) != 3 || len(cloud) != 1 {
			t.Fatalf("calls local %d, cloud %d; want 3 and 1", len(local), len(cloud))
		}
		for _, r := range local {
			wantSampling(t, r, num(defaultTemperature), num(defaultPresence))
		}
		wantSampling(t, cloud[0], nil, nil)
	})
}

// LGW-89: each candidate gets the defaults of its own entry.
func TestFallbackGetsItsOwnDefaults(t *testing.T) {
	t.Run("fallback from an entry without defaults", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{tune: withDefaults, local: answers, cloud: alwaysFail(fakeStatus(503, ""))})
			wantCompletion(t, e.post(t, body("cloud-first", "hi", ""), nil))
			local, cloud := e.local.calls(), e.cloud.calls()
			if len(local) != 1 || len(cloud) == 0 {
				t.Fatalf("calls local %d, cloud %d; want 1 and at least 1", len(local), len(cloud))
			}
			for _, r := range cloud {
				wantSampling(t, r, nil, nil)
			}
			wantSampling(t, local[0], num(defaultTemperature), num(defaultPresence))
		})
	})

	// Both entries support the fields and have other defaults.
	both := func(models []catalog.Entry) {
		withDefaults(models)
		s := &models[secondaryIndex]
		s.Provider, s.Locality = catalog.ProviderOllama, ""
		s.Capabilities = []string{"temperature", "presence_penalty"}
		s.DefaultTemperature, s.DefaultPresencePenalty = num(1.1), num(1.2)
	}
	cases := map[string]struct {
		extra                             string
		temperature, presence             float64
		nextTemperature, nextPresenceWant float64
	}{
		"fields absent": {"", defaultTemperature, defaultPresence, 1.1, 1.2},
		"request wins for every candidate": {
			extra: `"temperature":0,"presence_penalty":0`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRouteEnv(t, routeSetup{
					tune: both, cloud: forbidden(t),
					local: func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
						if req.Model == primaryModel {
							return alwaysFail(fakeStatus(503, ""))(ctx, req)
						}
						return fakeOK(req)
					},
				})
				wantCompletion(t, e.post(t, body("primary", "hi", tc.extra), nil))
				calls := e.local.calls()
				if len(calls) != 4 || calls[3].Model != secondaryModel {
					t.Fatalf("calls = %+v, want 3 of the primary and 1 of the fallback", calls)
				}
				wantSampling(t, calls[0], num(tc.temperature), num(tc.presence))
				wantSampling(t, calls[3], num(tc.nextTemperature), num(tc.nextPresenceWant))
			})
		})
	}
}

// LGW-89: a streamed request falls back the same way.
func TestStreamFallbackDoesNotInheritDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{
			tune: withDefaults,
			localStream: &streamScript{open: func(context.Context) error {
				return fakeStatus(503, "")
			}},
			cloudStream: &streamScript{recv: words("a"), res: stopped},
		})
		recFrames(t, e.post(t, body("primary", "hi", `"stream":true`), nil), "primary")
		local, cloud := e.local.calls(), e.cloud.calls()
		if len(local) == 0 || len(cloud) != 1 {
			t.Fatalf("calls local %d, cloud %d; want at least 1 and 1", len(local), len(cloud))
		}
		for _, r := range local {
			wantSampling(t, r, num(defaultTemperature), num(defaultPresence))
		}
		wantSampling(t, cloud[0], nil, nil)
	})
}

// LGW-89: a default does not change what the rule picks or which candidates remain.
func TestRuleRoutingWithDefaults(t *testing.T) {
	t.Run("short request", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{tune: withDefaults, local: answers, cloud: forbidden(t)})
		wantCompletion(t, e.post(t, body("auto", "hi", ""), nil))
		calls := e.local.calls()
		if len(calls) != 1 || calls[0].Model != primaryModel {
			t.Fatalf("local calls = %+v, want one of the primary", calls)
		}
		wantSampling(t, calls[0], num(defaultTemperature), num(defaultPresence))
	})
	t.Run("long request", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{tune: withDefaults, local: forbidden(t), cloud: answers})
		wantCompletion(t, e.post(t, body("auto", long, ""), nil))
		calls := e.cloud.calls()
		if len(calls) != 1 || calls[0].Model != secondaryModel {
			t.Fatalf("cloud calls = %+v, want one of the secondary", calls)
		}
		wantSampling(t, calls[0], nil, nil)
	})
	t.Run("long request with a temperature skips the cloud model", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{tune: withDefaults, local: answers, cloud: forbidden(t)})
		wantCompletion(t, e.post(t, body("auto", long, `"temperature":0`), nil))
		calls := e.local.calls()
		if len(calls) != 1 {
			t.Fatalf("local calls = %d, want 1", len(calls))
		}
		wantSampling(t, calls[0], num(0), num(defaultPresence))
	})
}
