package catalog

import (
	"slices"
	"strings"
	"testing"
)

// routed builds a catalog of one local and one cloud model; extra fields are added to
// them, and rules is the rules array.
func routed(localExtra, cloudExtra, rules string) string {
	s := `{"models":[` +
		`{"alias":"l","provider":"ollama","provider_model":"lm","capabilities":[]` + localExtra + `},` +
		`{"alias":"c","provider":"mock","provider_model":"cm","capabilities":[],"locality":"cloud","default_max_output_tokens":100` + cloudExtra + `}]`
	if rules != "" {
		s += `,"rules":` + rules
	}
	return s + "}"
}

func TestParseFallbackAndRules(t *testing.T) {
	const rule = `[{"alias":"r","local":"l","cloud":"c"}]`
	cases := map[string]struct {
		data string
		want []string // substrings of the error; none means the catalog is valid
	}{
		"fallback":          {data: routed(`,"fallback":"c"`, "", "")},
		"symmetric pair":    {data: routed(`,"fallback":"c"`, `,"fallback":"l"`, "")},
		"rule":              {data: routed("", "", rule)},
		"unknown fallback":  {data: routed(`,"fallback":"x"`, "", ""), want: []string{`"x"`}},
		"fallback to rule":  {data: routed(`,"fallback":"r"`, "", rule), want: []string{"rule, not a model"}},
		"fallback to self":  {data: routed(`,"fallback":"l"`, "", ""), want: []string{"itself"}},
		"rule without name": {data: routed("", "", `[{"alias":"","local":"l","cloud":"c"}]`), want: []string{"empty alias"}},
		"rule named like a model": {
			data: routed("", "", `[{"alias":"l","local":"l","cloud":"c"}]`), want: []string{`duplicate alias "l"`},
		},
		"two rules with one name": {
			data: routed("", "", `[{"alias":"r","local":"l","cloud":"c"},{"alias":"r","local":"l","cloud":"c"}]`),
			want: []string{`duplicate alias "r"`},
		},
		"local names a cloud model": {
			data: routed("", "", `[{"alias":"r","local":"c","cloud":"c"}]`), want: []string{`local "c" is a cloud model`},
		},
		"cloud names a local model": {
			data: routed("", "", `[{"alias":"r","local":"l","cloud":"l"}]`), want: []string{`cloud "l" is a local model`},
		},
		"unknown targets": {
			data: routed("", "", `[{"alias":"r","local":"x","cloud":"y"}]`), want: []string{`"x"`, `"y"`},
		},
		"missing targets": {
			data: routed("", "", `[{"alias":"r"}]`), want: []string{"empty local", "empty cloud"},
		},
		"unknown rule field": {
			data: routed("", "", `[{"alias":"r","local":"l","cloud":"c","threshold":5}]`), want: []string{"threshold"},
		},
		"all errors together": {
			data: routed(`,"fallback":"x"`, "", `[{"alias":"l","local":"c","cloud":"l"}]`),
			want: []string{`"x"`, "duplicate alias", "is a cloud model", "is a local model"},
		},
		"rules without models": {data: `{"models":[],"rules":` + rule + `}`, want: []string{"no models"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.data))
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("Parse() = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Parse() = nil, want an error")
			}
			for _, s := range tc.want {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("Parse() = %v, want it to contain %q", err, s)
				}
			}
		})
	}
}

func TestWithRules(t *testing.T) {
	base, err := Parse([]byte(routed("", "", "")))
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{Alias: "r", Local: "l", Cloud: "c"}
	got, err := base.WithRules(rule)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := got.LookupRule("r"); !ok || r != rule {
		t.Errorf("LookupRule = %+v, %v", r, ok)
	}
	if _, ok := got.Lookup("r"); ok {
		t.Error("Lookup found a rule: it is a model lookup")
	}
	if _, ok := got.LookupRule("l"); ok {
		t.Error("LookupRule found a model")
	}
	if want := []string{"l", "c", "r"}; !slices.Equal(got.Aliases(), want) {
		t.Errorf("Aliases() = %v, want %v", got.Aliases(), want)
	}
	if len(base.Rules) != 0 {
		t.Errorf("WithRules changed its receiver: %+v", base.Rules)
	}
	if _, err := got.WithRules(rule); err == nil {
		t.Error("WithRules accepted a duplicate rule")
	}
	if _, err := base.WithRules(Rule{Alias: "l", Local: "l", Cloud: "c"}); err == nil {
		t.Error("WithRules accepted a model's alias")
	}
	if with, err := got.With(Entry{Alias: "m", Provider: ProviderMock, ProviderModel: "m"}); err != nil ||
		len(with.Rules) != 1 {
		t.Errorf("With() = %+v, %v; want the rule kept", with.Rules, err)
	}
	if _, err := got.With(Entry{Alias: "r", Provider: ProviderMock, ProviderModel: "m"}); err == nil {
		t.Error("With accepted a model named like a rule")
	}
}

func TestEmbeddedMockRouting(t *testing.T) {
	c, err := Load(ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	fb, ok := c.Lookup("mock-fallback")
	if !ok || fb.Fallback != "mock-cloud" || fb.ProviderModel != "error" || fb.Cloud() {
		t.Errorf("mock-fallback = %+v, %v", fb, ok)
	}
	want := Rule{Alias: "mock-auto", Local: "default-chat", Cloud: "mock-cloud"}
	if r, ok := c.LookupRule("mock-auto"); !ok || r != want {
		t.Errorf("mock-auto = %+v, %v", r, ok)
	}
	// A fallback to the cloud is opt-in: the ollama catalog has none.
	o, err := Load(ProviderOllama, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range o.Models {
		if e.Fallback != "" {
			t.Errorf("ollama %q has fallback %q", e.Alias, e.Fallback)
		}
	}
}

func TestPolicyAllows(t *testing.T) {
	local := Entry{Provider: ProviderOllama}
	cloud := Entry{Provider: ProviderAnthropic, Locality: LocalityCloud}
	cases := map[string]struct {
		p                    Policy
		wantLocal, wantCloud bool
	}{
		"everything allowed": {Policy{}, true, true},
		"local only":         {Policy{LocalOnly: true}, true, false},
		"only anthropic":     {Policy{AllowedProviders: []string{"anthropic"}}, false, true},
		"only ollama":        {Policy{AllowedProviders: []string{"ollama"}}, true, false},
		"local only and only anthropic": {
			Policy{LocalOnly: true, AllowedProviders: []string{"anthropic"}}, false, false,
		},
		// Not reachable through ParseProviders or the column CHECK; fails closed.
		"empty list": {Policy{AllowedProviders: []string{}}, false, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.p.Allows(local); got != tc.wantLocal {
				t.Errorf("Allows(local) = %v, want %v", got, tc.wantLocal)
			}
			if got := tc.p.Allows(cloud); got != tc.wantCloud {
				t.Errorf("Allows(cloud) = %v, want %v", got, tc.wantCloud)
			}
		})
	}
}

func TestParseProviders(t *testing.T) {
	cases := map[string]struct {
		in      string
		want    []string
		wantErr bool
	}{
		"empty":           {in: ""},
		"blank":           {in: " \t "},
		"one":             {in: "ollama", want: []string{"ollama"}},
		"trim and case":   {in: " OLLAMA , Anthropic ", want: []string{"ollama", "anthropic"}},
		"all known":       {in: "anthropic,ollama,openai,mock", want: []string{"anthropic", "ollama", "openai", "mock"}},
		"unknown":         {in: "ollama,azure", wantErr: true},
		"duplicate":       {in: "ollama,Ollama", wantErr: true},
		"trailing comma":  {in: "ollama,", wantErr: true},
		"only a comma":    {in: ",", wantErr: true},
		"space separated": {in: "ollama anthropic", wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseProviders(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseProviders(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			}
			if !slices.Equal(got, tc.want) || (tc.want == nil && got != nil) {
				t.Errorf("ParseProviders(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}
