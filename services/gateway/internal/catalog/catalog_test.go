package catalog

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEmbeddedCatalogs(t *testing.T) {
	for _, p := range EmbeddedCatalogs {
		c, err := Load(p, "")
		if err != nil {
			t.Fatalf("Load(%q) = %v", p, err)
		}
		e, ok := c.Lookup("default-chat")
		if !ok {
			t.Fatalf("%s catalog has no default-chat", p)
		}
		if e.Provider != p {
			t.Errorf("%s catalog: default-chat served by %q", p, e.Provider)
		}
	}

	o, _ := Load(ProviderOllama, "")
	e, _ := o.Lookup("default-chat")
	if e.ProviderModel != "qwen3.5:4b" {
		t.Errorf("ollama default-chat = %q, want the pinned qwen3.5:4b", e.ProviderModel)
	}
	// qwen3.5:4b thinking is only on or off (/api/show thinking.values [false, true]);
	// "none" turns it off, so answers fit the output budget (LGW-40).
	if e.ReasoningEffort != "none" {
		t.Errorf("ollama default-chat reasoning_effort = %q, want none", e.ReasoningEffort)
	}
	m, _ := Load(ProviderMock, "")
	for _, me := range m.Models {
		if me.ReasoningEffort != "" {
			t.Errorf("mock %s has reasoning_effort %q", me.Alias, me.ReasoningEffort)
		}
	}
	for _, alias := range []string{"mock-broken-stream", "mock-error"} {
		if _, ok := m.Lookup(alias); !ok {
			t.Errorf("mock catalog lacks %s", alias)
		}
	}
}

func TestLoadUnknownProvider(t *testing.T) {
	if _, err := Load("openai", ""); err == nil {
		t.Error("Load(openai) succeeded")
	}
}

func TestLoadFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	data := `{"models":[{"alias":"local","provider":"ollama","provider_model":"llama3.2:3b","capabilities":["seed"]}]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load("mock", path) // the file wins over LLM_PROVIDER
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Aliases(); len(got) != 1 || got[0] != "local" {
		t.Errorf("aliases = %v", got)
	}
	if _, err := Load("ollama", filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]struct{ json, want string }{
		"empty":            {`{"models":[]}`, "no models"},
		"unknown field":    {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo","capability":[]}]}`, "unknown field"},
		"empty alias":      {`{"models":[{"alias":"","provider":"mock","provider_model":"echo"}]}`, "empty alias"},
		"duplicate alias":  {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo"},{"alias":"a","provider":"mock","provider_model":"error"}]}`, "duplicate alias"},
		"unknown provider": {`{"models":[{"alias":"a","provider":"openai","provider_model":"x"}]}`, "unknown provider"},
		"empty model":      {`{"models":[{"alias":"a","provider":"mock","provider_model":""}]}`, "empty provider_model"},
		"bad capability":   {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo","capabilities":["tools"]}]}`, "unknown capability"},
		"bad effort":       {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo","reasoning_effort":"turbo"}]}`, "unknown reasoning_effort"},
		"bad locality":     {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo","locality":"remote"}]}`, "unknown locality"},
		"upper locality":   {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo","locality":"Cloud"}]}`, "unknown locality"},
		"locality number":  {`{"models":[{"alias":"a","provider":"mock","provider_model":"echo","locality":1}]}`, "locality"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.json))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Parse = %v, want an error containing %q", err, c.want)
			}
		})
	}
}

func TestParseReasoningEffort(t *testing.T) {
	c, err := Parse([]byte(`{"models":[
		{"alias":"off","provider":"ollama","provider_model":"m","reasoning_effort":"none"},
		{"alias":"unset","provider":"ollama","provider_model":"m"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := c.Lookup("off"); e.ReasoningEffort != "none" {
		t.Errorf("off: reasoning_effort = %q, want none", e.ReasoningEffort)
	}
	if e, _ := c.Lookup("unset"); e.ReasoningEffort != "" {
		t.Errorf("unset: reasoning_effort = %q, want empty (provider default)", e.ReasoningEffort)
	}
}

func TestSupports(t *testing.T) {
	e := Entry{Capabilities: []string{"seed", "stop"}}
	if !e.Supports("seed") || e.Supports("temperature") {
		t.Errorf("Supports is wrong for %v", e.Capabilities)
	}
}

// locality is optional; only cloud makes the application's pii_mode apply (ADR-016).
func TestParseLocality(t *testing.T) {
	c, err := Parse([]byte(`{"models":[
		{"alias":"local","provider":"ollama","provider_model":"m","locality":"local"},
		{"alias":"cloud","provider":"mock","provider_model":"echo","locality":"cloud","default_max_output_tokens":100},
		{"alias":"unset","provider":"ollama","provider_model":"m"},
		{"alias":"empty","provider":"ollama","provider_model":"m","locality":""}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		locality string
		cloud    bool
	}{
		"local": {locality: LocalityLocal, cloud: false},
		"cloud": {locality: LocalityCloud, cloud: true},
		"unset": {locality: "", cloud: false},
		"empty": {locality: "", cloud: false},
	}
	for alias, tc := range cases {
		t.Run(alias, func(t *testing.T) {
			e, ok := c.Lookup(alias)
			if !ok {
				t.Fatalf("no entry %q", alias)
			}
			if e.Locality != tc.locality || e.Cloud() != tc.cloud {
				t.Errorf("locality = %q, Cloud() = %v; want %q, %v", e.Locality, e.Cloud(), tc.locality, tc.cloud)
			}
		})
	}
}

// The mock catalog has a cloud stand-in for redaction tests; every other embedded entry,
// including the real Ollama model, is local.
func TestEmbeddedLocality(t *testing.T) {
	m, err := Load(ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	mc, ok := m.Lookup("mock-cloud")
	if !ok {
		t.Fatal("mock catalog lacks mock-cloud")
	}
	if !mc.Cloud() || mc.Provider != ProviderMock || mc.ProviderModel != "echo" {
		t.Errorf("mock-cloud = %+v, want the mock echo model with locality cloud", mc)
	}
	for _, field := range Capabilities {
		if !mc.Supports(field) {
			t.Errorf("mock-cloud does not declare %q", field)
		}
	}
	for _, e := range m.Models {
		if e.Alias != "mock-cloud" && e.Cloud() {
			t.Errorf("mock %s is cloud, want local", e.Alias)
		}
	}

	o, err := Load(ProviderOllama, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range o.Models {
		if e.Cloud() {
			t.Errorf("ollama %s is cloud, want local", e.Alias)
		}
	}
	if e, _ := o.Lookup("default-chat"); e.Cloud() {
		t.Error("ollama default-chat is cloud")
	}
}

func TestCloud(t *testing.T) {
	cases := map[string]bool{"": false, LocalityLocal: false, LocalityCloud: true, "Cloud": false, "remote": false}
	for locality, want := range cases {
		if got := (Entry{Locality: locality}).Cloud(); got != want {
			t.Errorf("Entry{Locality: %q}.Cloud() = %v, want %v", locality, got, want)
		}
	}
}

// anthropicJSON is a catalog with one cloud anthropic entry; fields are added to the entry.
func anthropicJSON(fields string) string {
	return anthropicJSONLocality(`"locality":"cloud"`, fields)
}

// anthropicJSONLocality is anthropicJSON with locality (a JSON member, or "" for none).
func anthropicJSONLocality(locality, fields string) string {
	e := `"alias":"c","provider":"anthropic","provider_model":"claude-x"`
	for _, f := range []string{locality, fields} {
		if f != "" {
			e += "," + f
		}
	}
	return `{"models":[{` + e + `}]}`
}

// The Claude API is a cloud service: an anthropic entry must say "locality": "cloud", because
// an empty locality means local and a local entry would skip the PII policy (ADR-016).
func TestParseAnthropicLocality(t *testing.T) {
	const fields = `"default_max_output_tokens":100,"capabilities":["stop"]`
	cases := map[string]struct {
		locality string
		want     string // substring of the error; "" means accepted
	}{
		"cloud":   {locality: `"locality":"cloud"`},
		"missing": {locality: "", want: `locality must be "cloud" for provider "anthropic", got "local"`},
		"empty":   {locality: `"locality":""`, want: `locality must be "cloud" for provider "anthropic", got "local"`},
		"local":   {locality: `"locality":"local"`, want: `locality must be "cloud" for provider "anthropic", got "local"`},
		"null":    {locality: `"locality":null`, want: `locality must be "cloud"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := Parse([]byte(anthropicJSONLocality(tc.locality, fields)))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Parse = %v, want it accepted", err)
				}
				if e, _ := c.Lookup("c"); !e.Cloud() {
					t.Errorf("entry = %+v, want it cloud", e)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse = %v, want an error containing %q", err, tc.want)
			}
			if err != nil && !strings.Contains(err.Error(), `models[0] "c"`) {
				t.Errorf("error %q does not name the entry", err)
			}
		})
	}
	// Other providers keep the optional locality.
	for _, p := range []string{ProviderOllama, ProviderMock} {
		data := `{"models":[{"alias":"a","provider":"` + p + `","provider_model":"m"}]}`
		if _, err := Parse([]byte(data)); err != nil {
			t.Errorf("%s entry without locality: Parse = %v, want it accepted", p, err)
		}
	}
}

// LGW-56: the rules of the Claude API are checked when the catalog loads.
func TestParseAnthropicRejects(t *testing.T) {
	cases := map[string]struct{ json, want string }{
		"no default_max_output_tokens": {
			anthropicJSON(`"capabilities":["stop"]`), "default_max_output_tokens is required",
		},
		"zero default_max_output_tokens": {
			anthropicJSON(`"default_max_output_tokens":0`), "default_max_output_tokens must be at least 1",
		},
		"negative default_max_output_tokens": {
			anthropicJSON(`"default_max_output_tokens":-5`), "default_max_output_tokens must be at least 1",
		},
		"string default_max_output_tokens": {
			anthropicJSON(`"default_max_output_tokens":"16000"`), "default_max_output_tokens",
		},
		"effort none":    {anthropicJSON(`"default_max_output_tokens":100,"reasoning_effort":"none"`), `reasoning_effort "none"`},
		"effort minimal": {anthropicJSON(`"default_max_output_tokens":100,"reasoning_effort":"minimal"`), `reasoning_effort "minimal"`},
		"effort typo":    {anthropicJSON(`"default_max_output_tokens":100,"reasoning_effort":"turbo"`), `reasoning_effort "turbo"`},
		"unknown capability": {
			anthropicJSON(`"default_max_output_tokens":100,"capabilities":["tools"]`), "unknown capability",
		},
	}
	// Every capability except stop is one the Claude API rejects or does not have.
	for _, field := range Capabilities {
		if field == "stop" {
			continue
		}
		cases["capability "+field] = struct{ json, want string }{
			anthropicJSON(`"default_max_output_tokens":100,"capabilities":["stop","` + field + `"]`),
			`capability "` + field + `" is not supported`,
		}
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.json))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Parse = %v, want an error containing %q", err, c.want)
			}
		})
	}
}

func TestParseAnthropicAccepts(t *testing.T) {
	cases := map[string]string{
		"minimal":         anthropicJSON(`"default_max_output_tokens":1`),
		"stop capability": anthropicJSON(`"default_max_output_tokens":100,"capabilities":["stop"]`),
		"no effort":       anthropicJSON(`"default_max_output_tokens":100,"capabilities":[]`),
	}
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		cases["effort "+effort] = anthropicJSON(`"default_max_output_tokens":100,"reasoning_effort":"` + effort + `"`)
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := Parse([]byte(data))
			if err != nil {
				t.Fatalf("Parse = %v, want it accepted", err)
			}
			if e, _ := c.Lookup("c"); e.DefaultMaxOutputTokens == nil || e.MaxOutputTokensDefault() < 1 {
				t.Errorf("entry = %+v, want default_max_output_tokens kept", e)
			}
		})
	}
}

// The other providers keep their rules: default_max_output_tokens is optional (at least 1
// when set), "max" is not one of their efforts, and none/minimal and every capability stay
// allowed.
func TestParseOtherProvidersUnchanged(t *testing.T) {
	ok := map[string]string{
		"no default":     `{"models":[{"alias":"a","provider":"ollama","provider_model":"m"}]}`,
		"default set":    `{"models":[{"alias":"a","provider":"ollama","provider_model":"m","default_max_output_tokens":512}]}`,
		"effort none":    `{"models":[{"alias":"a","provider":"ollama","provider_model":"m","reasoning_effort":"none"}]}`,
		"effort minimal": `{"models":[{"alias":"a","provider":"mock","provider_model":"echo","reasoning_effort":"minimal"}]}`,
		"all capabilities": `{"models":[{"alias":"a","provider":"mock","provider_model":"echo","capabilities":` +
			`["temperature","top_p","stop","presence_penalty","frequency_penalty","seed","name"]}]}`,
	}
	for name, data := range ok {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data)); err != nil {
				t.Errorf("Parse = %v, want it accepted", err)
			}
		})
	}
	bad := map[string]struct{ json, want string }{
		"zero default": {
			`{"models":[{"alias":"a","provider":"ollama","provider_model":"m","default_max_output_tokens":0}]}`,
			"default_max_output_tokens must be at least 1",
		},
		"effort max": {
			`{"models":[{"alias":"a","provider":"ollama","provider_model":"m","reasoning_effort":"max"}]}`,
			"unknown reasoning_effort",
		},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.json))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Parse = %v, want an error containing %q", err, c.want)
			}
		})
	}
	o, err := Load(ProviderOllama, "")
	if err != nil {
		t.Fatal(err)
	}
	if o.HasProvider(ProviderAnthropic) {
		t.Error("the embedded ollama catalog has an anthropic entry")
	}
}

// LLM_PROVIDER selects a whole embedded catalog; anthropic has none.
func TestLoadAnthropicIsNotAnEmbeddedCatalog(t *testing.T) {
	if _, err := Load(ProviderAnthropic, ""); err == nil {
		t.Error("Load(anthropic) succeeded, want no embedded catalog")
	}
	if slices.Contains(EmbeddedCatalogs, ProviderAnthropic) {
		t.Errorf("EmbeddedCatalogs = %v, want no anthropic", EmbeddedCatalogs)
	}
	if !slices.Contains(Providers, ProviderAnthropic) {
		t.Errorf("Providers = %v, want anthropic", Providers)
	}
}

// The embedded claude entry: Claude Opus 5.5, cloud (so requests are redacted, ADR-016),
// only stop, effort medium and a 16000-token default.
func TestAnthropicEntries(t *testing.T) {
	entries, err := AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want one", entries)
	}
	e := entries[0]
	if e.Alias != "claude" || e.Provider != ProviderAnthropic || e.ProviderModel != "claude-opus-5-5" {
		t.Errorf("entry = %+v, want claude on anthropic with claude-opus-5-5", e)
	}
	if !e.Cloud() {
		t.Errorf("locality = %q, want cloud", e.Locality)
	}
	if !slices.Equal(e.Capabilities, []string{"stop"}) || e.ReasoningEffort != "medium" || e.MaxOutputTokensDefault() != 16000 {
		t.Errorf("entry = %+v, want capabilities [stop], effort medium, default_max_output_tokens 16000", e)
	}
	// Each call returns its own copy, so a caller that changes the model changes nothing else.
	entries[0].ProviderModel = "changed"
	again, err := AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	if again[0].ProviderModel != "claude-opus-5-5" {
		t.Errorf("second call model = %q, want the embedded one", again[0].ProviderModel)
	}
}

func TestWith(t *testing.T) {
	claude, err := AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range EmbeddedCatalogs {
		t.Run(p, func(t *testing.T) {
			c, err := Load(p, "")
			if err != nil {
				t.Fatal(err)
			}
			before := len(c.Models)
			got, err := c.With(claude...)
			if err != nil {
				t.Fatalf("With = %v", err)
			}
			if _, ok := got.Lookup("claude"); !ok || !got.HasProvider(ProviderAnthropic) {
				t.Errorf("aliases = %v, want claude added", got.Aliases())
			}
			if len(got.Models) != before+1 {
				t.Errorf("models = %d, want %d", len(got.Models), before+1)
			}
			if len(c.Models) != before || c.HasProvider(ProviderAnthropic) {
				t.Error("With changed the original catalog")
			}
		})
	}
	t.Run("duplicate alias", func(t *testing.T) {
		c, err := Parse([]byte(`{"models":[{"alias":"claude","provider":"mock","provider_model":"echo"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.With(claude...); err == nil || !strings.Contains(err.Error(), `duplicate alias "claude"`) {
			t.Errorf("With = %v, want a duplicate alias error", err)
		}
	})
	t.Run("invalid entry", func(t *testing.T) {
		c, err := Load(ProviderMock, "")
		if err != nil {
			t.Fatal(err)
		}
		bad := Entry{Alias: "bad", Provider: ProviderAnthropic, ProviderModel: "m"} // no default_max_output_tokens
		if _, err := c.With(bad); err == nil || !strings.Contains(err.Error(), "default_max_output_tokens") {
			t.Errorf("With = %v, want the entry rejected", err)
		}
	})
	// An added entry gets the locality rule too: With is no way around the PII policy.
	t.Run("local anthropic entry", func(t *testing.T) {
		c, err := Load(ProviderMock, "")
		if err != nil {
			t.Fatal(err)
		}
		local := claude[0]
		local.Locality = ""
		if _, err := c.With(local); err == nil || !strings.Contains(err.Error(), `locality must be "cloud"`) {
			t.Errorf("With = %v, want the local anthropic entry rejected", err)
		}
	})
}

// LocalityName spells out the empty default.
func TestLocalityName(t *testing.T) {
	cases := map[string]string{"": LocalityLocal, LocalityLocal: LocalityLocal, LocalityCloud: LocalityCloud}
	for in, want := range cases {
		if got := (Entry{Locality: in}).LocalityName(); got != want {
			t.Errorf("Entry{Locality: %q}.LocalityName() = %q, want %q", in, got, want)
		}
	}
}
