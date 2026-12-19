package catalog

import (
	"strings"
	"testing"
)

// LGW-59: a cloud attempt reserves its worst-case cost, so a cloud entry needs an output
// bound for the requests that set none.
func TestCloudEntryNeedsDefaultMaxOutputTokens(t *testing.T) {
	entry := func(extra string) string {
		return `{"models":[{"alias":"c","provider":"mock","provider_model":"echo","locality":"cloud"` + extra + `}]}`
	}
	cases := map[string]struct {
		data string
		want string // empty means valid
	}{
		"missing":        {entry(""), "default_max_output_tokens is required for a cloud model"},
		"zero":           {entry(`,"default_max_output_tokens":0`), "at least 1"},
		"set":            {entry(`,"default_max_output_tokens":1024`), ""},
		"local without":  {`{"models":[{"alias":"l","provider":"mock","provider_model":"echo","locality":"local"}]}`, ""},
		"unset locality": {`{"models":[{"alias":"l","provider":"ollama","provider_model":"m"}]}`, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.data))
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("Parse() = %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("Parse() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	t.Run("With rejects a cloud entry without it", func(t *testing.T) {
		base, err := Parse([]byte(`{"models":[{"alias":"l","provider":"mock","provider_model":"echo"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		cloud := Entry{Alias: "c", Provider: ProviderMock, ProviderModel: "echo", Locality: LocalityCloud}
		if _, err := base.With(cloud); err == nil {
			t.Error("With accepted a cloud entry without default_max_output_tokens")
		}
	})
}

func TestEmbeddedMockCloudOutputBound(t *testing.T) {
	m, err := Load(ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	mc, ok := m.Lookup("mock-cloud")
	if !ok {
		t.Fatal("mock catalog lacks mock-cloud")
	}
	if got := mc.MaxOutputTokensDefault(); got != 1024 {
		t.Errorf("mock-cloud default_max_output_tokens = %d, want 1024", got)
	}
}

func TestHasCloud(t *testing.T) {
	cases := map[string]struct {
		data string
		want bool
	}{
		"local only":     {`{"models":[{"alias":"l","provider":"ollama","provider_model":"m"}]}`, false},
		"explicit local": {`{"models":[{"alias":"l","provider":"ollama","provider_model":"m","locality":"local"}]}`, false},
		"with a cloud model": {
			`{"models":[{"alias":"l","provider":"ollama","provider_model":"m"},` +
				`{"alias":"c","provider":"mock","provider_model":"echo","locality":"cloud","default_max_output_tokens":10}]}`,
			true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := Parse([]byte(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			if got := c.HasCloud(); got != tc.want {
				t.Errorf("HasCloud = %v, want %v", got, tc.want)
			}
		})
	}
	if (Catalog{}).HasCloud() {
		t.Error("an empty catalog has a cloud model")
	}
	for _, p := range EmbeddedCatalogs {
		t.Run("embedded "+p, func(t *testing.T) {
			c, err := Load(p, "")
			if err != nil {
				t.Fatal(err)
			}
			if want := p == ProviderMock; c.HasCloud() != want {
				t.Errorf("HasCloud = %v, want %v", c.HasCloud(), want)
			}
		})
	}
}
