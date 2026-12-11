package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedCatalogs(t *testing.T) {
	for _, p := range Providers {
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
		{"alias":"cloud","provider":"mock","provider_model":"echo","locality":"cloud"},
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

// LocalityName spells out the empty default.
func TestLocalityName(t *testing.T) {
	cases := map[string]string{"": LocalityLocal, LocalityLocal: LocalityLocal, LocalityCloud: LocalityCloud}
	for in, want := range cases {
		if got := (Entry{Locality: in}).LocalityName(); got != want {
			t.Errorf("Entry{Locality: %q}.LocalityName() = %q, want %q", in, got, want)
		}
	}
}
