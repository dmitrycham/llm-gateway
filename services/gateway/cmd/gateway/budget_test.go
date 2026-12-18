package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const testScopeID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"

func tokens(n int64) *int64 { return &n }

// A catalog with a cloud model needs a workspace limit at startup (spec §6.4); the error
// names both variables.
func TestCheckBudgetLimits(t *testing.T) {
	maxOut := 10
	local := catalog.Entry{Alias: "l", Provider: "mock", ProviderModel: "echo"}
	cloud := catalog.Entry{
		Alias: "c", Provider: "mock", ProviderModel: "echo", Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
	}
	cases := map[string]struct {
		cat     catalog.Catalog
		limits  store.Limits
		wantErr bool
	}{
		"cloud, both off":      {catalog.Catalog{Models: []catalog.Entry{local, cloud}}, store.Limits{}, true},
		"cloud, usd only":      {catalog.Catalog{Models: []catalog.Entry{cloud}}, store.Limits{USD: "10"}, false},
		"cloud, tokens only":   {catalog.Catalog{Models: []catalog.Entry{cloud}}, store.Limits{Tokens: tokens(5)}, false},
		"cloud, zero tokens":   {catalog.Catalog{Models: []catalog.Entry{cloud}}, store.Limits{Tokens: tokens(0)}, false},
		"local only, both off": {catalog.Catalog{Models: []catalog.Entry{local}}, store.Limits{}, false},
		"empty catalog":        {catalog.Catalog{}, store.Limits{}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := checkBudgetLimits(tc.cat, config.Config{BudgetWorkspace: tc.limits})
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkBudgetLimits = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				for _, v := range []string{"GATEWAY_BUDGET_WORKSPACE_USD", "GATEWAY_BUDGET_WORKSPACE_TOKENS"} {
					if !strings.Contains(err.Error(), v) {
						t.Errorf("error %q does not name %s", err, v)
					}
				}
			}
		})
	}
}

// Through run: the mock catalog has the cloud stand-in mock-cloud, the ollama catalog is
// local only. Indexing limits play no part in the check.
func TestRunBudgetStartupCheck(t *testing.T) {
	const usd, tok = "GATEWAY_BUDGET_WORKSPACE_USD", "GATEWAY_BUDGET_WORKSPACE_TOKENS"
	cases := map[string]struct {
		env     map[string]string
		wantErr []string // empty: run gets as far as listening
	}{
		"cloud catalog, both workspace limits off": {
			env:     map[string]string{"LLM_PROVIDER": "mock", usd: "off", tok: "off"},
			wantErr: []string{usd, tok},
		},
		"cloud catalog, usd off, tokens set": {env: map[string]string{"LLM_PROVIDER": "mock", usd: "off", tok: "1000"}},
		"cloud catalog, defaults":            {env: map[string]string{"LLM_PROVIDER": "mock"}},
		"cloud catalog, indexing off only": {
			env: map[string]string{"LLM_PROVIDER": "mock", "GATEWAY_BUDGET_INDEXING_USD": "off"},
		},
		"local catalog, both off": {env: map[string]string{"LLM_PROVIDER": "ollama", usd: "off"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			errBoom := errors.New("boom")
			listened := false
			listen := func(context.Context, string) (net.Listener, error) {
				listened = true
				return nil, errBoom
			}
			err := run(func(k string) string { return tc.env[k] }, slog.New(slog.DiscardHandler), listen)
			if len(tc.wantErr) == 0 {
				if !errors.Is(err, errBoom) {
					t.Fatalf("run() = %v, want it to start and fail at listen", err)
				}
				return
			}
			if listened || err == nil || errors.Is(err, errBoom) {
				t.Fatalf("run() = %v (listened %v), want a startup error", err, listened)
			}
			for _, s := range tc.wantErr {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("run() = %v, want it to contain %q", err, s)
				}
			}
		})
	}
}

// Argument errors are reported before config.Load, so before any database access.
func TestBudgetCmdRejectsBadArgs(t *testing.T) {
	cases := map[string]struct {
		args    []string
		wantErr string
	}{
		"no subcommand":      {nil, "set or show"},
		"unknown subcommand": {[]string{"delete"}, "set or show"},
		"set: no flags":      {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID}, "--usd, --tokens"},
		"set: no scope":      {[]string{"set", "--scope-id", testScopeID, "--usd", "5"}, "--scope"},
		"set: bad scope":     {[]string{"set", "--scope", "site", "--scope-id", testScopeID, "--usd", "5"}, "--scope"},
		"set: empty scope":   {[]string{"set", "--scope", "", "--scope-id", testScopeID, "--usd", "5"}, "--scope"},
		"set: no scope id":   {[]string{"set", "--scope", "workspace", "--usd", "5"}, "--scope-id"},
		"set: bad scope id":  {[]string{"set", "--scope", "workspace", "--scope-id", "nope", "--usd", "5"}, "--scope-id"},
		"set: urn scope id": {
			[]string{"set", "--scope", "workspace", "--scope-id", "urn:uuid:" + testScopeID, "--usd", "5"}, "--scope-id",
		},
		"set: braced scope id": {
			[]string{"set", "--scope", "workspace", "--scope-id", "{" + testScopeID + "}", "--usd", "5"}, "--scope-id",
		},
		"set: bad usd":         {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--usd", "1e3"}, "--usd"},
		"set: negative usd":    {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--usd", "-1"}, "--usd"},
		"set: empty usd":       {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--usd", ""}, "--usd"},
		"set: bad tokens":      {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--tokens", "1.5"}, "--tokens"},
		"set: negative tokens": {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--tokens", "-1"}, "--tokens"},
		"set: extra argument": {
			[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--usd", "5", "extra"}, "unexpected arguments",
		},
		"set: unknown flag": {[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--eur", "5"}, "not defined"},
		"set: flag without value": {
			[]string{"set", "--scope", "workspace", "--scope-id", testScopeID, "--usd"}, "needs an argument",
		},
		"show: no scope id": {[]string{"show", "--scope", "workspace"}, "--scope-id"},
		"show: bad scope":   {[]string{"show", "--scope", "x", "--scope-id", testScopeID}, "--scope"},
		"show: usd is a set flag": {
			[]string{"show", "--scope", "workspace", "--scope-id", testScopeID, "--usd", "5"}, "not defined",
		},
		"show: extra argument": {[]string{"show", "--scope", "workspace", "--scope-id", testScopeID, "x"}, "unexpected arguments"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			getenv := func(k string) string {
				t.Errorf("getenv(%q) called: config loaded despite bad arguments", k)
				return ""
			}
			var stdout, stderr bytes.Buffer
			err := budgetCmd(t.Context(), tc.args, getenv, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("budgetCmd(%q) = %v, want an error containing %q", tc.args, err, tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

func TestBudgetCmdHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := budgetCmd(t.Context(), []string{"set", "-h"}, func(string) string { return "" }, &stdout, &stderr)
	if !errors.Is(err, flag.ErrHelp) {
		t.Errorf("budgetCmd(set -h) = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(stderr.String(), "--usd") && !strings.Contains(stderr.String(), "-usd") {
		t.Errorf("help %q does not describe the flags", stderr.String())
	}
	// A flag that is left out keeps the limit in force: the help must say so, since the first
	// `set` of a workspace must not silently drop its default USD limit.
	if strings.Count(stderr.String(), "unchanged") < 2 {
		t.Errorf("help %q does not say that a flag left out keeps its limit", stderr.String())
	}
}

// A bad database URL stops the command after the arguments pass and before any output.
func TestBudgetCmdRejectsBadConfig(t *testing.T) {
	getenv := func(k string) string {
		if k == "GATEWAY_DATABASE_URL" {
			return "postgres://u:secretpw@h:bad-port/db"
		}
		return ""
	}
	var stdout, stderr bytes.Buffer
	err := budgetCmd(t.Context(), []string{"show", "--scope", "workspace", "--scope-id", testScopeID}, getenv, &stdout, &stderr)
	if err == nil {
		t.Fatal("budgetCmd accepted a bad database URL")
	}
	if strings.Contains(err.Error(), "secretpw") || strings.Contains(stdout.String()+stderr.String(), "secretpw") {
		t.Error("the database password leaked")
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

func TestParseBudgetArgs(t *testing.T) {
	cases := map[string]struct {
		args                  []string
		usdSet, tokensSet     bool
		wantUSD               string
		wantTokens            *int64
		wantScope             string
		wantUpperCaseIDParsed bool
	}{
		"usd": {args: []string{"--usd", "12.5"}, usdSet: true, wantUSD: "12.5"},
		"tokens": {
			args: []string{"--tokens", "42"}, tokensSet: true, wantTokens: tokens(42),
		},
		"both": {
			args: []string{"--usd", "1", "--tokens", "2"}, usdSet: true, tokensSet: true, wantUSD: "1", wantTokens: tokens(2),
		},
		"usd off":    {args: []string{"--usd", "off"}, usdSet: true},
		"tokens off": {args: []string{"--tokens", "off"}, tokensSet: true},
		"both off, parsed here, refused in run": {
			args: []string{"--usd", "off", "--tokens", "off"}, usdSet: true, tokensSet: true,
		},
		"zero usd":    {args: []string{"--usd", "0"}, usdSet: true, wantUSD: "0"},
		"zero tokens": {args: []string{"--tokens", "0"}, tokensSet: true, wantTokens: tokens(0)},
		"indexing scope": {
			args: []string{"--scope", "indexing", "--usd", "3"}, usdSet: true, wantUSD: "3", wantScope: "indexing",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			scope := tc.wantScope
			if scope == "" {
				scope = "workspace"
			}
			args := append([]string{"--scope", scope, "--scope-id", testScopeID}, tc.args...)
			if tc.wantScope != "" {
				args = append([]string{"--scope-id", testScopeID}, tc.args...)
			}
			a, err := parseBudgetArgs("set", args, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			if a.scope != scope || a.scopeID != uuid.MustParse(testScopeID) {
				t.Errorf("scope %q id %s", a.scope, a.scopeID)
			}
			if a.change.SetUSD != tc.usdSet || a.change.SetTokens != tc.tokensSet {
				t.Errorf("SetUSD %v SetTokens %v, want %v %v", a.change.SetUSD, a.change.SetTokens, tc.usdSet, tc.tokensSet)
			}
			if a.change.USD != tc.wantUSD {
				t.Errorf("USD = %q, want %q", a.change.USD, tc.wantUSD)
			}
			switch {
			case (a.change.Tokens == nil) != (tc.wantTokens == nil):
				t.Errorf("Tokens = %v, want %v", a.change.Tokens, tc.wantTokens)
			case a.change.Tokens != nil && *a.change.Tokens != *tc.wantTokens:
				t.Errorf("Tokens = %d, want %d", *a.change.Tokens, *tc.wantTokens)
			}
		})
	}
	t.Run("an upper-case UUID is accepted", func(t *testing.T) {
		a, err := parseBudgetArgs("show", []string{"--scope", "workspace", "--scope-id", strings.ToUpper(testScopeID)}, &bytes.Buffer{})
		if err != nil || a.scopeID != uuid.MustParse(testScopeID) {
			t.Errorf("parseBudgetArgs = %+v, %v", a, err)
		}
	})
}

// setCall is one SetBudgetLimits call as the fake store saw it.
type setCall struct {
	scope    string
	scopeID  uuid.UUID
	change   store.LimitsChange
	defaults store.Limits
}

// fakeBudgetStore answers SetBudgetLimits with limits or setErr, and BudgetStatus with
// status or statusErr, and records the calls. The merge of an omitted limit is the store's
// job (DB tests); here the command's part is tested: what it asks for and what it prints.
type fakeBudgetStore struct {
	status      store.BudgetStatus
	statusErr   error
	statusCalls int
	limits      store.Limits // the stored limits SetBudgetLimits returns
	setErr      error
	setCalls    []setCall
}

func (f *fakeBudgetStore) SetBudgetLimits(_ context.Context, scope string, scopeID uuid.UUID, c store.LimitsChange,
	defaults store.Limits,
) (store.Limits, error) {
	f.setCalls = append(f.setCalls, setCall{scope, scopeID, c, defaults})
	return f.limits, f.setErr
}

func (f *fakeBudgetStore) BudgetStatus(context.Context, string, uuid.UUID) (store.BudgetStatus, error) {
	f.statusCalls++
	return f.status, f.statusErr
}

// cliDefaults are the configured limits the tests pass to run.
var cliDefaults = store.Limits{USD: "10", Tokens: tokens(7)}

func runBudget(t *testing.T, fake *fakeBudgetStore, args ...string) (string, error) {
	t.Helper()
	return runBudgetScope(t, fake, "workspace", args...)
}

func runBudgetScope(t *testing.T, fake *fakeBudgetStore, scope string, args ...string) (string, error) {
	t.Helper()
	a, err := parseBudgetArgs(args[0], append([]string{"--scope", scope, "--scope-id", testScopeID}, args[1:]...), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err = a.run(t.Context(), fake, cliDefaults, &stdout)
	return stdout.String(), err
}

func TestBudgetSetRun(t *testing.T) {
	cases := map[string]struct {
		args       []string
		wantChange store.LimitsChange
		stored     store.Limits // what the store answers
		setErr     error
		wantOut    []string
		wantErr    string
	}{
		"both flags": {
			args:       []string{"--usd", "20", "--tokens", "500"},
			wantChange: store.LimitsChange{Limits: store.Limits{USD: "20", Tokens: tokens(500)}, SetUSD: true, SetTokens: true},
			// The command prints what the store holds: PostgreSQL's numeric text, not the input.
			stored:  store.Limits{USD: "20.000000000", Tokens: tokens(500)},
			wantOut: []string{"scope: workspace", "scope_id: " + testScopeID, "limit_usd: 20.000000000", "limit_tokens: 500"},
		},
		"usd only asks to keep the tokens": {
			args:       []string{"--usd", "9"},
			wantChange: store.LimitsChange{Limits: store.Limits{USD: "9"}, SetUSD: true},
			stored:     store.Limits{USD: "9.000000000", Tokens: tokens(77)},
			wantOut:    []string{"limit_usd: 9.000000000", "limit_tokens: 77"},
		},
		"tokens only asks to keep the usd": {
			args:       []string{"--tokens", "10"},
			wantChange: store.LimitsChange{Limits: store.Limits{Tokens: tokens(10)}, SetTokens: true},
			stored:     store.Limits{USD: "5.000000000", Tokens: tokens(10)},
			wantOut:    []string{"limit_usd: 5.000000000", "limit_tokens: 10"},
		},
		// The first set of a workspace without stored limits: the store keeps the default USD
		// limit, and the command shows it instead of "off".
		"tokens only, default usd stays": {
			args:       []string{"--tokens", "5000000"},
			wantChange: store.LimitsChange{Limits: store.Limits{Tokens: tokens(5000000)}, SetTokens: true},
			stored:     store.Limits{USD: "10.000000000", Tokens: tokens(5000000)},
			wantOut:    []string{"limit_usd: 10.000000000", "limit_tokens: 5000000"},
		},
		"usd off": {
			args:       []string{"--usd", "off"},
			wantChange: store.LimitsChange{SetUSD: true},
			stored:     store.Limits{Tokens: tokens(77)},
			wantOut:    []string{"limit_usd: off", "limit_tokens: 77"},
		},
		"tokens off": {
			args:       []string{"--tokens", "off"},
			wantChange: store.LimitsChange{SetTokens: true},
			stored:     store.Limits{USD: "5.000000000"},
			wantOut:    []string{"limit_usd: 5.000000000", "limit_tokens: off"},
		},
		"zero limits are limits": {
			args:       []string{"--usd", "0", "--tokens", "0"},
			wantChange: store.LimitsChange{Limits: store.Limits{USD: "0", Tokens: tokens(0)}, SetUSD: true, SetTokens: true},
			stored:     store.Limits{USD: "0.000000000", Tokens: tokens(0)},
			wantOut:    []string{"limit_usd: 0.000000000", "limit_tokens: 0"},
		},
		"both off": {
			args:       []string{"--usd", "off", "--tokens", "off"},
			wantChange: store.LimitsChange{SetUSD: true, SetTokens: true},
			setErr:     store.ErrNoLimit, wantErr: "at least one limit",
		},
		"the last limit off": {
			args:       []string{"--usd", "off"},
			wantChange: store.LimitsChange{SetUSD: true},
			setErr:     store.ErrNoLimit, wantErr: "at least one limit",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeBudgetStore{limits: tc.stored, setErr: tc.setErr}
			out, err := runBudget(t, fake, append([]string{"set"}, tc.args...)...)
			if len(fake.setCalls) != 1 {
				t.Fatalf("SetBudgetLimits called %d times, want 1", len(fake.setCalls))
			}
			c := fake.setCalls[0]
			if c.scope != "workspace" || c.scopeID != uuid.MustParse(testScopeID) {
				t.Errorf("scope %q id %s", c.scope, c.scopeID)
			}
			if c.change.SetUSD != tc.wantChange.SetUSD || c.change.SetTokens != tc.wantChange.SetTokens ||
				c.change.USD != tc.wantChange.USD || (c.change.Tokens == nil) != (tc.wantChange.Tokens == nil) ||
				(c.change.Tokens != nil && *c.change.Tokens != *tc.wantChange.Tokens) {
				t.Errorf("change = %+v, want %+v", c.change, tc.wantChange)
			}
			if c.defaults.USD != cliDefaults.USD || c.defaults.Tokens != cliDefaults.Tokens {
				t.Errorf("defaults = %+v, want the ones run was given: %+v", c.defaults, cliDefaults)
			}
			if fake.statusCalls != 0 {
				t.Errorf("set read the status %d times; the store merges inside its transaction", fake.statusCalls)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("run = %v, want an error containing %q", err, tc.wantErr)
				}
				if errors.Is(err, store.ErrNoLimit) {
					t.Errorf("run = %v, want an operator's message instead of the store's sentinel", err)
				}
				if out != "" {
					t.Errorf("printed %q despite the error", out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range tc.wantOut {
				if !strings.Contains(out, s+"\n") {
					t.Errorf("output %q lacks the line %q", out, s)
				}
			}
		})
	}

	t.Run("indexing scope", func(t *testing.T) {
		fake := &fakeBudgetStore{limits: store.Limits{USD: "3.000000000"}}
		out, err := runBudgetScope(t, fake, "indexing", "set", "--usd", "3")
		if err != nil {
			t.Fatal(err)
		}
		if len(fake.setCalls) != 1 || fake.setCalls[0].scope != "indexing" {
			t.Errorf("calls = %+v, want one for the indexing scope", fake.setCalls)
		}
		if !strings.Contains(out, "scope: indexing\n") {
			t.Errorf("output %q does not name the indexing scope", out)
		}
	})
	t.Run("store errors", func(t *testing.T) {
		boom := errors.New("db down")
		out, err := runBudget(t, &fakeBudgetStore{setErr: boom}, "set", "--usd", "5")
		if !errors.Is(err, boom) || out != "" {
			t.Errorf("set = %q, %v; want the store error and no output", out, err)
		}
	})
	t.Run("a failed output write is reported", func(t *testing.T) {
		a, err := parseBudgetArgs("set", []string{"--scope", "workspace", "--scope-id", testScopeID, "--usd", "1"}, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		err = a.run(t.Context(), &fakeBudgetStore{limits: store.Limits{USD: "1"}}, cliDefaults, failingWriter{})
		if err == nil {
			t.Error("run = nil, want the write error")
		}
	})
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestBudgetShowRun(t *testing.T) {
	t.Run("limits and period", func(t *testing.T) {
		fake := &fakeBudgetStore{status: store.BudgetStatus{
			Limits: &store.Limits{USD: "10", Tokens: tokens(1000)},
			Period: &store.BudgetPeriod{
				Start: "2026-12-01", Limits: store.Limits{USD: "10"}, ReservedUSD: "0.5", SpentUSD: "1.25",
				ReservedTokens: 40, SpentTokens: 90,
			},
		}}
		out, err := runBudget(t, fake, "show")
		if err != nil {
			t.Fatal(err)
		}
		want := "scope: workspace\nscope_id: " + testScopeID + "\n" +
			"limit_usd: 10\nlimit_tokens: 1000\n" +
			"period_start: 2026-12-01\nperiod_limit_usd: 10\nperiod_limit_tokens: off\n" +
			"reserved_usd: 0.5\nspent_usd: 1.25\nreserved_tokens: 40\nspent_tokens: 90\n"
		if out != want {
			t.Errorf("output:\n%s\nwant:\n%s", out, want)
		}
		if len(fake.setCalls) != 0 {
			t.Error("show changed the limits")
		}
	})
	t.Run("no limits row and no period", func(t *testing.T) {
		out, err := runBudget(t, &fakeBudgetStore{}, "show")
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"limit_usd: default\n", "limit_tokens: default\n", "period_start: none\n"} {
			if !strings.Contains(out, s) {
				t.Errorf("output %q lacks %q", out, s)
			}
		}
		if strings.Contains(out, "reserved_usd") {
			t.Errorf("output %q shows amounts without a period", out)
		}
	})
	t.Run("store error", func(t *testing.T) {
		boom := errors.New("db down")
		if out, err := runBudget(t, &fakeBudgetStore{statusErr: boom}, "show"); !errors.Is(err, boom) || out != "" {
			t.Errorf("show = %q, %v; want the store error and no output", out, err)
		}
	})
}
