package routing_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
)

const threshold = 10

// router has a local model "local" (ollama) that falls back to "cloud" (mock), a lone
// local "solo" and the rule "auto".
func router(t *testing.T) *routing.Router {
	t.Helper()
	cat := catalog.Catalog{
		Models: []catalog.Entry{
			{Alias: "local", Provider: catalog.ProviderOllama, ProviderModel: "l", Fallback: "cloud"},
			{Alias: "cloud", Provider: catalog.ProviderMock, ProviderModel: "c", Locality: catalog.LocalityCloud, Fallback: "solo"},
			{Alias: "solo", Provider: catalog.ProviderOllama, ProviderModel: "s"},
		},
		Rules: []catalog.Rule{{Alias: "auto", Local: "local", Cloud: "cloud"}},
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderOllama: mock.New(0), catalog.ProviderMock: mock.New(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	return routing.New(cat, reg, threshold)
}

func text(n int) []provider.Message {
	return []provider.Message{{Role: provider.RoleUser, Content: strings.Repeat("x", n)}}
}

func aliases(routes []provider.Route) []string {
	var out []string
	for _, r := range routes {
		out = append(out, r.Entry.Alias)
	}
	return out
}

func TestCandidates(t *testing.T) {
	localOnly := catalog.Policy{LocalOnly: true}
	mockOnly := catalog.Policy{AllowedProviders: []string{"mock"}}
	ollamaOnly := catalog.Policy{AllowedProviders: []string{"ollama"}}
	cases := map[string]struct {
		alias   string
		msgs    []provider.Message
		policy  catalog.Policy
		want    []string
		wantErr error
	}{
		"model with fallback, one level only": {alias: "local", want: []string{"local", "cloud"}},
		"model without fallback":              {alias: "solo", want: []string{"solo"}},
		"rule, no messages":                   {alias: "auto", want: []string{"local", "cloud"}},
		"rule, at the threshold":              {alias: "auto", msgs: text(threshold), want: []string{"local", "cloud"}},
		"rule, one above":                     {alias: "auto", msgs: text(threshold + 1), want: []string{"cloud", "local"}},
		"rule, long but local only":           {alias: "auto", msgs: text(100), policy: localOnly, want: []string{"local"}},
		"local only drops the fallback":       {alias: "local", policy: localOnly, want: []string{"local"}},
		"rule, length summed over messages": {
			alias: "auto", msgs: append(text(threshold), text(1)...), want: []string{"cloud", "local"},
		},
		"rule, code points and not bytes": {
			alias: "auto", msgs: []provider.Message{{Content: strings.Repeat("я", threshold)}},
			want: []string{"local", "cloud"},
		},
		"primary excluded":  {alias: "local", policy: mockOnly, want: []string{"cloud"}},
		"fallback excluded": {alias: "local", policy: ollamaOnly, want: []string{"local"}},
		"local only on a cloud model keeps its local fallback": {
			alias: "cloud", policy: localOnly, want: []string{"solo"},
		},
		"nothing allowed": {
			alias: "solo", policy: mockOnly, wantErr: routing.ErrNotAllowed,
		},
		"rule with nothing allowed": {
			alias: "auto", policy: catalog.Policy{LocalOnly: true, AllowedProviders: []string{"mock"}},
			wantErr: routing.ErrNotAllowed,
		},
		"unknown alias":  {alias: "nope", wantErr: provider.ErrUnknownModel},
		"provider model": {alias: "l", wantErr: provider.ErrUnknownModel},
	}
	r := router(t)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := r.Candidates(tc.alias, tc.msgs, tc.policy)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if !slices.Equal(aliases(got), tc.want) {
				t.Errorf("candidates = %v, want %v", aliases(got), tc.want)
			}
			for _, rt := range got {
				if rt.Adapter == nil {
					t.Errorf("%s has no adapter", rt.Entry.Alias)
				}
			}
		})
	}
}

// The router is shared by every request; run with -race.
func TestCandidatesConcurrent(t *testing.T) {
	r := router(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, err := r.Candidates("auto", text(i), catalog.Policy{LocalOnly: i%2 == 0}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestMessageChars(t *testing.T) {
	cases := map[string]struct {
		msgs []provider.Message
		want int
	}{
		"none":     {nil, 0},
		"ascii":    {text(3), 3},
		"cyrillic": {[]provider.Message{{Content: "привет"}}, 6},
		"emoji":    {[]provider.Message{{Content: "a🙂"}}, 2},
		"content and name of every message": {
			[]provider.Message{{Content: "ab", Name: "bob"}, {Content: "c"}, {Name: "я"}}, 7,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := routing.MessageChars(tc.msgs); got != tc.want {
				t.Errorf("MessageChars = %d, want %d", got, tc.want)
			}
		})
	}
}
