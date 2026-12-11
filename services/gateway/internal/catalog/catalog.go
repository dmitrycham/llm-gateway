// Package catalog loads the gateway's model catalog: the public model aliases, the
// adapter and provider model behind each one, and the optional request fields each
// model honours (ADR-013).
package catalog

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
)

// Provider names. Each one has an adapter in internal/provider.
const (
	ProviderOllama = "ollama"
	ProviderMock   = "mock"
)

// Providers lists the known provider names; the embedded catalogs are named after them.
var Providers = []string{ProviderOllama, ProviderMock}

// Capabilities are the optional request fields a model can declare (ADR-013 field
// table). A request that sets a field the model does not declare never reaches it.
var Capabilities = []string{
	"temperature", "top_p", "stop", "presence_penalty", "frequency_penalty", "seed", "name",
}

// ReasoningEfforts are the allowed values of an entry's reasoning_effort (the OpenAI
// set). The list is checked at load time because Ollama silently resolves an
// unsupported name to the model's default, so a typo would leave thinking on unnoticed.
// Which of them a model honours is checked by hand (Ollama: POST /api/show,
// thinking.values) before a value goes into a catalog.
var ReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh"}

// Localities of a model: where the provider runs. Personal-data redaction (pii_mode)
// applies to cloud models only (ADR-016).
const (
	LocalityLocal = "local"
	LocalityCloud = "cloud"
)

// Localities are the allowed values of an entry's locality; empty means local.
var Localities = []string{LocalityLocal, LocalityCloud}

//go:embed ollama.json mock.json
var embedded embed.FS

// Entry is one public model alias.
type Entry struct {
	Alias         string   `json:"alias"`
	Provider      string   `json:"provider"`
	ProviderModel string   `json:"provider_model"`
	Capabilities  []string `json:"capabilities"`
	// ReasoningEffort is a gateway-side setting sent with every call to this model;
	// clients cannot set it (ADR-013 closed schema). Empty means the provider default.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Locality says whether the provider runs locally or in the cloud. Empty means local.
	// It is set per entry, not per provider, so the mock adapter can stand in for a cloud
	// model in tests (mock-cloud).
	Locality string `json:"locality,omitempty"`
}

// Cloud reports whether requests to the model leave the deployment, so the
// application's pii_mode applies to them (ADR-016).
func (e Entry) Cloud() bool {
	return e.Locality == LocalityCloud
}

// LocalityName returns the entry's locality, with the empty default spelled out.
func (e Entry) LocalityName() string {
	if e.Cloud() {
		return LocalityCloud
	}
	return LocalityLocal
}

// Supports reports whether the model honours the optional request field.
func (e Entry) Supports(field string) bool {
	return slices.Contains(e.Capabilities, field)
}

// Catalog is a validated list of entries with unique aliases.
type Catalog struct {
	Models []Entry `json:"models"`
}

// Load returns the catalog in the file at path, or the embedded catalog of the
// provider (LLM_PROVIDER) when path is empty.
func Load(provider, path string) (Catalog, error) {
	var (
		data []byte
		err  error
	)
	if path != "" {
		data, err = os.ReadFile(path) //nolint:gosec // path comes from the operator's config
	} else {
		if !slices.Contains(Providers, provider) {
			return Catalog{}, fmt.Errorf("catalog: no embedded catalog for provider %q", provider)
		}
		data, err = embedded.ReadFile(provider + ".json")
		path = "embedded " + provider + ".json"
	}
	if err != nil {
		return Catalog{}, fmt.Errorf("catalog: %w", err)
	}
	c, err := Parse(data)
	if err != nil {
		return Catalog{}, fmt.Errorf("catalog %s: %w", path, err)
	}
	return c, nil
}

// Parse decodes and validates a catalog. Unknown JSON fields are errors, so a typo in
// a field name cannot silently drop a setting.
func Parse(data []byte) (Catalog, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Catalog
	if err := dec.Decode(&c); err != nil {
		return Catalog{}, fmt.Errorf("decode: %w", err)
	}
	if err := c.validate(); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

func (c Catalog) validate() error {
	if len(c.Models) == 0 {
		return errors.New("no models")
	}
	var errs []error
	seen := make(map[string]bool, len(c.Models))
	for i, m := range c.Models {
		switch {
		case m.Alias == "":
			errs = append(errs, fmt.Errorf("models[%d]: empty alias", i))
		case seen[m.Alias]:
			errs = append(errs, fmt.Errorf("models[%d]: duplicate alias %q", i, m.Alias))
		}
		seen[m.Alias] = true
		if !slices.Contains(Providers, m.Provider) {
			errs = append(errs, fmt.Errorf("models[%d] %q: unknown provider %q", i, m.Alias, m.Provider))
		}
		if m.ProviderModel == "" {
			errs = append(errs, fmt.Errorf("models[%d] %q: empty provider_model", i, m.Alias))
		}
		for _, field := range m.Capabilities {
			if !slices.Contains(Capabilities, field) {
				errs = append(errs, fmt.Errorf("models[%d] %q: unknown capability %q", i, m.Alias, field))
			}
		}
		if m.ReasoningEffort != "" && !slices.Contains(ReasoningEfforts, m.ReasoningEffort) {
			errs = append(errs, fmt.Errorf("models[%d] %q: unknown reasoning_effort %q", i, m.Alias, m.ReasoningEffort))
		}
		if m.Locality != "" && !slices.Contains(Localities, m.Locality) {
			errs = append(errs, fmt.Errorf("models[%d] %q: unknown locality %q", i, m.Alias, m.Locality))
		}
	}
	return errors.Join(errs...)
}

// Lookup returns the entry for a public alias.
func (c Catalog) Lookup(alias string) (Entry, bool) {
	i := slices.IndexFunc(c.Models, func(e Entry) bool { return e.Alias == alias })
	if i < 0 {
		return Entry{}, false
	}
	return c.Models[i], true
}

// Aliases returns the public aliases in catalog order.
func (c Catalog) Aliases() []string {
	out := make([]string, len(c.Models))
	for i, m := range c.Models {
		out[i] = m.Alias
	}
	return out
}
