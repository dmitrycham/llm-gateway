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
	ProviderOllama    = "ollama"
	ProviderMock      = "mock"
	ProviderAnthropic = "anthropic"
)

// Providers lists the known provider names: the providers a catalog entry may use.
var Providers = []string{ProviderOllama, ProviderMock, ProviderAnthropic}

// EmbeddedCatalogs lists the providers that have a whole embedded catalog, which
// LLM_PROVIDER selects. The anthropic entries are not one: they are added to the loaded
// catalog when the Claude API key is set (AnthropicEntries).
var EmbeddedCatalogs = []string{ProviderOllama, ProviderMock}

// Capabilities are the optional request fields a model can declare (ADR-013 field
// table). A request that sets a field the model does not declare never reaches it.
var Capabilities = []string{
	"temperature", "top_p", "stop", "presence_penalty", "frequency_penalty", "seed", "name",
}

// AnthropicCapabilities are the only capabilities an anthropic entry may declare
// (ADR-013): the Claude API rejects temperature, top_p, the penalties and seed, and has
// no message name. A catalog that claims them is an error, so such a request is refused
// by the capability check instead of failing at the provider.
var AnthropicCapabilities = []string{"stop"}

// ReasoningEfforts are the allowed values of an entry's reasoning_effort (the OpenAI
// set). The list is checked at load time because Ollama silently resolves an
// unsupported name to the model's default, so a typo would leave thinking on unnoticed.
// Which of them a model honours is checked by hand (Ollama: POST /api/show,
// thinking.values) before a value goes into a catalog.
var ReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh"}

// AnthropicReasoningEfforts are the allowed reasoning_effort values of an anthropic
// entry: the Claude API's output_config.effort values. Claude has no "none" or
// "minimal".
var AnthropicReasoningEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// Localities of a model: where the provider runs. Personal-data redaction (pii_mode)
// applies to cloud models only (ADR-016).
const (
	LocalityLocal = "local"
	LocalityCloud = "cloud"
)

// Localities are the allowed values of an entry's locality; empty means local.
var Localities = []string{LocalityLocal, LocalityCloud}

//go:embed ollama.json mock.json anthropic.json
var embedded embed.FS

// anthropicFile holds the embedded Claude entries (AnthropicEntries).
const anthropicFile = "anthropic.json"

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
	// DefaultMaxOutputTokens is the output limit sent when the client sets none. The
	// Claude API requires max_tokens, so anthropic entries must set it (ADR-013); the
	// other adapters ignore it for now. Nil means unset; a pointer, so that an explicit 0
	// is an error rather than "unset".
	DefaultMaxOutputTokens *int `json:"default_max_output_tokens,omitempty"`
}

// MaxOutputTokensDefault returns DefaultMaxOutputTokens, or 0 when it is unset.
func (e Entry) MaxOutputTokensDefault() int {
	if e.DefaultMaxOutputTokens == nil {
		return 0
	}
	return *e.DefaultMaxOutputTokens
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
		if !slices.Contains(EmbeddedCatalogs, provider) {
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
		if m.Locality != "" && !slices.Contains(Localities, m.Locality) {
			errs = append(errs, fmt.Errorf("models[%d] %q: unknown locality %q", i, m.Alias, m.Locality))
		}
		if m.DefaultMaxOutputTokens != nil && *m.DefaultMaxOutputTokens < 1 {
			errs = append(errs, fmt.Errorf("models[%d] %q: default_max_output_tokens must be at least 1, got %d",
				i, m.Alias, *m.DefaultMaxOutputTokens))
		}
		if m.Provider == ProviderAnthropic {
			errs = append(errs, validateAnthropic(i, m)...)
		} else if m.ReasoningEffort != "" && !slices.Contains(ReasoningEfforts, m.ReasoningEffort) {
			errs = append(errs, fmt.Errorf("models[%d] %q: unknown reasoning_effort %q", i, m.Alias, m.ReasoningEffort))
		}
	}
	return errors.Join(errs...)
}

// validateAnthropic applies the rules of the Claude API to an anthropic entry (ADR-013).
func validateAnthropic(i int, m Entry) []error {
	var errs []error
	if m.DefaultMaxOutputTokens == nil {
		// The Claude API requires max_tokens, so a request without one needs this default.
		errs = append(errs, fmt.Errorf("models[%d] %q: default_max_output_tokens is required for provider %q",
			i, m.Alias, ProviderAnthropic))
	}
	if m.Locality != LocalityCloud {
		// The Claude API is a cloud service: an entry that counted as local (an empty
		// locality means local) would skip the PII policy (ADR-016). Explicit, not a default,
		// so a catalog reads the same as the gateway treats it.
		errs = append(errs, fmt.Errorf("models[%d] %q: locality must be %q for provider %q, got %q",
			i, m.Alias, LocalityCloud, ProviderAnthropic, m.LocalityName()))
	}
	for _, field := range m.Capabilities {
		if slices.Contains(Capabilities, field) && !slices.Contains(AnthropicCapabilities, field) {
			errs = append(errs, fmt.Errorf("models[%d] %q: capability %q is not supported by provider %q (allowed: %v)",
				i, m.Alias, field, ProviderAnthropic, AnthropicCapabilities))
		}
	}
	if m.ReasoningEffort != "" && !slices.Contains(AnthropicReasoningEfforts, m.ReasoningEffort) {
		errs = append(errs, fmt.Errorf("models[%d] %q: reasoning_effort %q is not supported by provider %q (allowed: %v)",
			i, m.Alias, m.ReasoningEffort, ProviderAnthropic, AnthropicReasoningEfforts))
	}
	return errs
}

// AnthropicEntries returns the embedded Claude entries (the claude alias). They are added
// to the loaded catalog when the Claude API key is set (cmd/gateway).
func AnthropicEntries() ([]Entry, error) {
	data, err := embedded.ReadFile(anthropicFile)
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("catalog embedded %s: %w", anthropicFile, err)
	}
	return c.Models, nil
}

// HasProvider reports whether any entry uses the provider.
func (c Catalog) HasProvider(provider string) bool {
	return slices.ContainsFunc(c.Models, func(e Entry) bool { return e.Provider == provider })
}

// With returns a copy of the catalog with entries added at the end, validated again, so
// an alias that is already in the catalog is an error.
func (c Catalog) With(entries ...Entry) (Catalog, error) {
	out := Catalog{Models: slices.Concat(c.Models, entries)}
	if err := out.validate(); err != nil {
		return Catalog{}, fmt.Errorf("catalog: %w", err)
	}
	return out, nil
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
