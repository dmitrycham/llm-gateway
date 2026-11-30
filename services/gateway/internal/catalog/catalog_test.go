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
