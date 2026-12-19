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

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// LGW-67: X-Site-ID on internal chat, the site budget and site_id on usage rows.

const testSiteID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b"

// The limits of a new site period that the test handlers get from WithSiteBudget.
var internalSiteDefaults = store.Limits{USD: "0.5"}

var testSiteUUID = uuid.NullUUID{UUID: uuid.MustParse(testSiteID), Valid: true}

// siteRequest is a valid chat request of the site.
func siteRequest(t *testing.T, operation string) *http.Request {
	t.Helper()
	req := newChatRequest(t.Context(), internalChatBody(operation, ""))
	req.Header.Set(internalapi.SiteIDHeader, testSiteID)
	return req
}

// newSiteEnv is newBudgetEnv with the site budget wired: same catalog, same aliases.
func newSiteEnv(t *testing.T, alias string, local, cloud *stubChat, spy *budgetSpy) *budgetEnv {
	t.Helper()
	maxOut := 512
	cat := catalog.Catalog{
		Models: []catalog.Entry{
			{
				Alias: "local", Provider: catalog.ProviderOllama, ProviderModel: "local-model",
				Capabilities: []string{}, Fallback: "cloud",
			},
			{
				Alias: "cloud", Provider: catalog.ProviderAnthropic, ProviderModel: "cloud-model",
				Capabilities: []string{}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
			},
			{
				Alias: "cloud-first", Provider: catalog.ProviderAnthropic, ProviderModel: "cloud-first-model",
				Capabilities: []string{}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
				Fallback: "solo-local",
			},
			{Alias: "solo-local", Provider: catalog.ProviderOllama, ProviderModel: "solo-model", Capabilities: []string{}},
		},
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderOllama: local, catalog.ProviderAnthropic: cloud,
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &chatEnv{rec: &fakeRecorder{}, obs: &fakeObserver{}, logs: &bytes.Buffer{}, gens: &fakeGenerations{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := internalapi.NewChat(internalapi.ChatConfig{
		Router:        routing.New(cat, reg, internalThreshold),
		CondenseModel: alias, GenerateModel: alias, MaxDeadline: 10 * time.Second,
	}, e.rec, e.obs, logger).WithRetry(retrier(nil)).WithGenerations(e.gens)
	h = h.WithBudget(spy, internalBudgetDefaults, internalBudgetTTL).WithSiteBudget(internalSiteDefaults)
	e.h = chatChain(h)
	return &budgetEnv{chatEnv: e, local: local, cloud: cloud, spy: spy}
}

func siteExhausted(int) error { return &store.BudgetExceededError{Scope: store.ScopeSite} }

// AC6: the header is optional; an empty, repeated or non-canonical value is a 400 that names
// it, before any claim, reservation or provider call.
func TestInternalChatSiteIDHeader(t *testing.T) {
	type hdr struct{ values []string } // nil: the header is absent
	invalid := map[string]hdr{
		"empty":                    {[]string{""}},
		"repeated":                 {[]string{testSiteID, testSiteID}},
		"repeated, one empty":      {[]string{testSiteID, ""}},
		"malformed":                {[]string{"not-a-uuid"}},
		"32 hex digits":            {[]string{strings.ReplaceAll(testSiteID, "-", "")}},
		"urn form":                 {[]string{"urn:uuid:" + testSiteID}},
		"braced":                   {[]string{"{" + testSiteID + "}"}},
		"36 characters, not hex":   {[]string{strings.Repeat("z", 36)}},
		"leading space":            {[]string{" " + testSiteID}},
		"hyphens in the wrong set": {[]string{strings.ReplaceAll(testSiteID, "-", "") + "----"}},
	}
	for name, tc := range invalid {
		t.Run("invalid: "+name, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newSiteEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
			req := keyedRequest(t.Context(), internalChatBody("generate", ""))
			// Direct map access needs the canonical key that Header.Values looks up.
			req.Header[http.CanonicalHeaderKey(internalapi.SiteIDHeader)] = tc.values
			env := assertAPIError(t, serve(e.h, req), http.StatusBadRequest, apierror.TypeInvalidRequest,
				apierror.CodeInvalidRequest, false, internalapi.SiteIDHeader)
			if !strings.Contains(env.Error.Message, internalapi.SiteIDHeader) {
				t.Errorf("message %q does not name the header", env.Error.Message)
			}
			if n := len(spy.requests()); n != 0 {
				t.Errorf("reservations = %d, want none", n)
			}
			if n := e.gens.claimCount(); n != 0 {
				t.Errorf("claims = %d, want none", n)
			}
			if rows := e.rec.all(); len(rows) != 0 {
				t.Errorf("RecordAttempt calls = %+v, want none", rows)
			}
		})
	}

	t.Run("checked before the idempotency headers", func(t *testing.T) {
		e := newChatEnv(localEntry(), &stubChat{})
		req := newChatRequest(t.Context(), internalChatBody("generate", ""))
		req.Header.Set(internalapi.SiteIDHeader, "nope")
		req.Header.Set(keyHashHeader, "zz") // invalid, and the request hash is missing
		assertAPIError(t, serve(e.h, req), http.StatusBadRequest, apierror.TypeInvalidRequest,
			apierror.CodeInvalidRequest, false, internalapi.SiteIDHeader)
		e.assertNoAttempt(t)
	})
	t.Run("checked after the workspace", func(t *testing.T) {
		e := newChatEnv(localEntry(), &stubChat{})
		req := newChatRequest(t.Context(), internalChatBody("generate", ""))
		req.Header.Set(internalapi.SiteIDHeader, "nope")
		req.Header.Set(internalapi.WorkspaceIDHeader, "also-nope")
		assertAPIError(t, serve(e.h, req), http.StatusBadRequest, apierror.TypeInvalidRequest,
			apierror.CodeInvalidRequest, false, internalapi.WorkspaceIDHeader)
	})

	for _, op := range []string{"condense", "generate"} {
		t.Run("valid, "+op, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newSiteEnv(t, "cloud", forbiddenStub(t), cloudStub(), spy)
			if rr := serve(e.h, siteRequest(t, op)); rr.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rr.Code, rr.Body)
			}
			reqs := spy.requests()
			if len(reqs) != 1 || reqs[0].Site == nil {
				t.Fatalf("reservations = %+v, want one with a site", reqs)
			}
			if got := reqs[0].Site; got.ID != testSiteUUID.UUID || got.Defaults.USD != internalSiteDefaults.USD || got.Defaults.Tokens != nil {
				t.Errorf("Site = %+v, want %s with the defaults of WithSiteBudget", got, testSiteID)
			}
			if r := reqs[0]; r.Scope != store.ScopeWorkspace || r.ScopeID != uuid.MustParse(testWorkspaceID) {
				t.Errorf("ReserveRequest = %+v, want the workspace's", r)
			}
			// The workspace's own defaults are unchanged by the site.
			if spy.defaults[0] != internalBudgetDefaults {
				t.Errorf("workspace defaults = %+v, want %+v", spy.defaults[0], internalBudgetDefaults)
			}
			rows := e.rec.all()
			if len(rows) != 1 || rows[0].usage.SiteID != testSiteUUID {
				t.Errorf("rows = %+v, want one with site_id %s", rows, testSiteID)
			}
		})
	}

	t.Run("absent: only the workspace budget, site_id NULL", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newSiteEnv(t, "cloud", forbiddenStub(t), cloudStub(), spy)
		if rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", ""))); rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
		if reqs := spy.requests(); len(reqs) != 1 || reqs[0].Site != nil {
			t.Errorf("reservations = %+v, want one without a site", reqs)
		}
		if rows := e.rec.all(); len(rows) != 1 || rows[0].usage.SiteID.Valid {
			t.Errorf("rows = %+v, want one with a NULL site_id", rows)
		}
	})
	t.Run("a site with a local model: no reservation, site_id stored", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newSiteEnv(t, "solo-local", &stubChat{}, forbiddenStub(t), spy)
		if rr := serve(e.h, siteRequest(t, "generate")); rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
		if n := len(spy.requests()); n != 0 {
			t.Errorf("reservations = %d, want none for a local model", n)
		}
		if rows := e.rec.all(); len(rows) != 1 || rows[0].usage.SiteID != testSiteUUID || rows[0].usage.ReservationID.Valid {
			t.Errorf("rows = %+v, want one with the site_id and no reservation", rows)
		}
	})
}

// AC7 and the routes that do not declare the header: embeddings and the lookup ignore it,
// valid or not.
func TestSiteIDHeaderIgnoredElsewhere(t *testing.T) {
	t.Run("embeddings", func(t *testing.T) {
		for _, v := range []string{testSiteID, "nope", ""} {
			rec := &fakeRecorder{}
			h := newChain(mock.New(0), defaultConfig(), rec, &fakeObserver{}, nil)
			req := newValidRequest(t.Context(), `{"operation":"embed_query","texts":["q"]}`)
			req.Header.Set(internalapi.SiteIDHeader, v)
			if rr := serve(h, req); rr.Code != http.StatusOK {
				t.Errorf("X-Site-ID %q: status %d, want 200; body %s", v, rr.Code, rr.Body)
			}
			for _, r := range rec.all() {
				if r.usage.SiteID.Valid {
					t.Errorf("X-Site-ID %q: embedding usage row has a site_id %v", v, r.usage.SiteID)
				}
			}
		}
	})
	t.Run("lookup", func(t *testing.T) {
		base := serve(newLookupEnv().h, newLookupRequest(t.Context())).Code
		for _, v := range []string{testSiteID, "nope", ""} {
			req := newLookupRequest(t.Context())
			req.Header.Set(internalapi.SiteIDHeader, v)
			if got := serve(newLookupEnv().h, req).Code; got != base {
				t.Errorf("X-Site-ID %q: status %d, want %d as without the header", v, got, base)
			}
		}
	})
}

// AC2: an exhausted site budget is a 402 with scope site and its own message; the provider is
// not called and nothing is recorded. A workspace refusal keeps its text.
func TestInternalChatSiteRefusal(t *testing.T) {
	for _, op := range []string{"condense", "generate"} {
		t.Run(op, func(t *testing.T) {
			spy := &budgetSpy{refuse: siteExhausted}
			e := newSiteEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
			env := assertAPIError(t, serve(e.h, siteRequest(t, op)), http.StatusPaymentRequired,
				apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, false, "")
			if env.Error.Details["scope"] != store.ScopeSite {
				t.Errorf("details = %v, want scope site", env.Error.Details)
			}
			if env.Error.Message != "The budget for this site is exhausted" {
				t.Errorf("message = %q", env.Error.Message)
			}
			if rows := e.rec.all(); len(rows) != 0 {
				t.Errorf("RecordAttempt calls = %+v, want none", rows)
			}
			if got := len(spy.requests()); got != 1 {
				t.Errorf("reservation attempts = %d, want 1", got)
			}
			if rel := spy.releases(); len(rel) != 0 {
				t.Errorf("releases = %v, want none: nothing was reserved", rel)
			}
		})
	}

	t.Run("a workspace refusal keeps the workspace text", func(t *testing.T) {
		spy := &budgetSpy{refuse: exhaustedBudget}
		e := newSiteEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
		env := assertAPIError(t, serve(e.h, siteRequest(t, "generate")), http.StatusPaymentRequired,
			apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, false, "")
		if env.Error.Details["scope"] != store.ScopeWorkspace || env.Error.Message != "The budget for this workspace is exhausted" {
			t.Errorf("error = %+v, want the workspace's", env.Error)
		}
	})
	t.Run("the refusal of a retry ends the call, the first attempt keeps its row with the site", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			spy := &budgetSpy{refuse: func(call int) error {
				if call == 2 {
					return siteExhausted(call)
				}
				return nil
			}}
			e := newSiteEnv(t, "cloud", forbiddenStub(t), failing(serverError("boom")), spy)
			env := assertAPIError(t, serve(e.h, siteRequest(t, "generate")), http.StatusPaymentRequired,
				apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, false, "")
			if env.Error.Details["scope"] != store.ScopeSite {
				t.Errorf("details = %v", env.Error.Details)
			}
			wantRows(t, e.rec, store.OutcomeError)
			if got := e.rec.all()[0].usage.SiteID; got != testSiteUUID {
				t.Errorf("site_id = %v, want %s", got, testSiteID)
			}
		})
	})
	t.Run("a local fallback answers 200 with the site_id and no reservation", func(t *testing.T) {
		spy := &budgetSpy{refuse: siteExhausted}
		e := newSiteEnv(t, "cloud-first", &stubChat{}, forbiddenStub(t), spy)
		if rr := serve(e.h, siteRequest(t, "generate")); rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s; want the local model's answer", rr.Code, rr.Body)
		}
		rows := e.rec.all()
		if len(rows) != 1 {
			t.Fatalf("rows = %+v, want one", rows)
		}
		u := rows[0].usage
		if u.SiteID != testSiteUUID || u.ReservationID.Valid || u.ChargeReserved || u.Provider != catalog.ProviderOllama {
			t.Errorf("usage row = %+v, want an unreserved local attempt with the site_id", u)
		}
		if n := len(e.cloud.calls()); n != 0 {
			t.Errorf("cloud calls = %d", n)
		}
	})
}

// A store failure of a site reservation is a 503 like the workspace's.
func TestInternalChatSiteStoreFailure(t *testing.T) {
	spy := &budgetSpy{refuse: storeDown}
	e := newSiteEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
	assertAPIError(t, serve(e.h, siteRequest(t, "generate")), http.StatusServiceUnavailable, apierror.TypeAPI,
		apierror.CodeDependencyUnavailable, true, "")
	if rows := e.rec.all(); len(rows) != 0 {
		t.Errorf("RecordAttempt calls = %+v, want none", rows)
	}
}

// Acceptance 5 and test case 17: every recorded attempt of a call with a site has the
// site_id, whatever its outcome; a call without a site has NULL on every row.
func TestInternalChatSiteIDOnEveryAttempt(t *testing.T) {
	check := func(t *testing.T, e *budgetEnv, want uuid.NullUUID, wantRows int) {
		t.Helper()
		rows := e.rec.all()
		if len(rows) != wantRows {
			t.Fatalf("rows = %d, want %d", len(rows), wantRows)
		}
		for i, r := range rows {
			if r.usage.SiteID != want {
				t.Errorf("row %d site_id = %v, want %v", i+1, r.usage.SiteID, want)
			}
		}
	}
	for name, site := range map[string]uuid.NullUUID{"with a site": testSiteUUID, "without a site": {}} {
		req := func(t *testing.T) *http.Request {
			r := newChatRequest(t.Context(), internalChatBody("generate", ""))
			if site.Valid {
				r.Header.Set(internalapi.SiteIDHeader, testSiteID)
			}
			return r
		}
		t.Run(name+": retry", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var n int
				cloud := &stubChat{fn: func(ctx context.Context, r provider.ChatRequest) (provider.ChatResult, error) {
					if n++; n == 1 {
						return provider.ChatResult{}, serverError("boom")
					}
					return cloudStub().fn(ctx, r)
				}}
				e := newSiteEnv(t, "cloud", forbiddenStub(t), cloud, &budgetSpy{})
				if rr := serve(e.h, req(t)); rr.Code != http.StatusOK {
					t.Fatalf("status %d, body %s", rr.Code, rr.Body)
				}
				check(t, e, site, 2)
			})
		})
		t.Run(name+": fallback from a failing local model to the cloud", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				spy := &budgetSpy{}
				e := newSiteEnv(t, "local", failing(serverError("boom")), cloudStub(), spy)
				if rr := serve(e.h, req(t)); rr.Code != http.StatusOK {
					t.Fatalf("status %d, body %s", rr.Code, rr.Body)
				}
				rows := e.rec.all()
				if len(rows) < 2 {
					t.Fatalf("rows = %d, want the failed local attempts and the cloud answer", len(rows))
				}
				check(t, e, site, len(rows))
				// Only the cloud attempt reserves, and only a call with a site reserves in a site.
				reqs := spy.requests()
				if len(reqs) != 1 || (reqs[0].Site != nil) != site.Valid {
					t.Errorf("reservations = %+v, want one, with a site = %v", reqs, site.Valid)
				}
			})
		})
		t.Run(name+": all attempts fail", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newSiteEnv(t, "cloud", forbiddenStub(t), failing(serverError("boom")), &budgetSpy{})
				if rr := serve(e.h, req(t)); rr.Code == http.StatusOK {
					t.Fatalf("status 200, want a failure")
				}
				rows := e.rec.all()
				if len(rows) == 0 {
					t.Fatal("no rows")
				}
				check(t, e, site, len(rows))
			})
		})
		t.Run(name+": keyed generate, the finish carries the site_id", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var n int
				cloud := &stubChat{fn: func(ctx context.Context, r provider.ChatRequest) (provider.ChatResult, error) {
					if n++; n == 1 {
						return provider.ChatResult{}, serverError("boom")
					}
					return cloudStub().fn(ctx, r)
				}}
				e := newSiteEnv(t, "cloud", forbiddenStub(t), cloud, &budgetSpy{})
				r := req(t)
				r.Header.Set(keyHashHeader, testKeyHash)
				r.Header.Set(requestHashHeader, testRequestHash)
				if rr := serve(e.h, r); rr.Code != http.StatusOK {
					t.Fatalf("status %d, body %s", rr.Code, rr.Body)
				}
				// The first, failed attempt has its own row; the last one is stored by the finish.
				check(t, e, site, 1)
				fin := e.gens.finishCalls()
				if len(fin) != 1 || fin[0].attempt == nil || !fin[0].committed {
					t.Fatalf("finish = %+v, want one committed with an attempt", fin)
				}
				if got := fin[0].attempt.Usage.SiteID; got != site {
					t.Errorf("finish attempt site_id = %v, want %v", got, site)
				}
				if fin[0].attempt.Usage.Attempt != 2 {
					t.Errorf("finish attempt = %d, want 2", fin[0].attempt.Usage.Attempt)
				}
			})
		})
	}
}

// Test case 18 and decision "the site is not part of the generation key": a stored answer is
// replayed while the site budget refuses everything, and the replay reserves nothing.
func TestGenerateReplayIgnoresSiteBudget(t *testing.T) {
	spy := &budgetSpy{}
	stub := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{Content: "paid answer", Model: req.Model, FinishReason: provider.FinishStop}, nil
	}}
	e := newChatEnvWith(cloudEntry(), stub, func(h *internalapi.ChatHandler) {
		h.WithBudget(spy, internalBudgetDefaults, internalBudgetTTL).WithSiteBudget(internalSiteDefaults)
	})
	keyed := func(site string) *http.Request {
		r := keyedRequest(t.Context(), internalChatBody("generate", ""))
		if site != "" {
			r.Header.Set(internalapi.SiteIDHeader, site)
		}
		return r
	}

	if first := decodeReply(t, serve(e.h, keyed(testSiteID))); first.Content != "paid answer" || first.Replayed {
		t.Fatalf("first = %+v", first)
	}
	before := len(spy.requests())
	spy.mu.Lock()
	spy.refuse = siteExhausted
	spy.mu.Unlock()

	for name, site := range map[string]string{"same site": testSiteID, "another site": "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2c", "no site": ""} {
		got := decodeReply(t, serve(e.h, keyed(site)))
		if !got.Replayed || got.Content != "paid answer" {
			t.Errorf("%s: replay = %+v, want the stored answer", name, got)
		}
	}
	if n := len(spy.requests()); n != before {
		t.Errorf("reservations = %d, want %d: a replay reserves nothing", n, before)
	}
	if n := len(stub.calls()); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if rows := e.rec.all(); len(rows) != 0 {
		t.Errorf("RecordAttempt rows = %d: the first attempt is stored by the finish, replays add none", len(rows))
	}
	fin := e.gens.finishCalls()
	if len(fin) != 1 || fin[0].attempt == nil || fin[0].attempt.Usage.SiteID != testSiteUUID {
		t.Errorf("finish = %+v, want one attempt with the site_id", fin)
	}
}

// Without WithSiteBudget the site defaults are empty; the budgeter gets them as they are (the
// store then refuses to create a period without a limit, a 503: a missed wiring is loud).
func TestInternalChatWithoutSiteBudgetWiring(t *testing.T) {
	spy := &budgetSpy{}
	e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloudStub(), spy)
	rr := serve(e.h, siteRequest(t, "generate"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rr.Code, rr.Body)
	}
	reqs := spy.requests()
	if len(reqs) != 1 || reqs[0].Site == nil || !reqs[0].Site.Defaults.Unset() {
		t.Errorf("reservations = %+v, want a site with empty defaults", reqs)
	}
}

// The body of a site refusal is the public error envelope, so a caller can read the scope.
func TestInternalChatSiteRefusalBody(t *testing.T) {
	spy := &budgetSpy{refuse: siteExhausted}
	e := newSiteEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
	rr := serve(e.h, siteRequest(t, "generate"))
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != apierror.CodeBudgetExceeded || body.Error.Details["scope"] != "site" {
		t.Errorf("body = %s", rr.Body)
	}
}
