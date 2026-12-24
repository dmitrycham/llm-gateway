package catalog

import (
	"strings"
	"testing"
)

// sameValue reports whether two optional numbers are both unset or both set to one value.
func sameValue(got, want *float64) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

// LGW-89: the two defaults are optional, their limits are accepted, and 0 is a value.
func TestParseDefaults(t *testing.T) {
	num := func(v float64) *float64 { return &v }
	cases := map[string]struct {
		fields                string
		temperature, presence *float64
	}{
		"absent":       {},
		"null":         {fields: `"default_temperature":null,"default_presence_penalty":null`},
		"zero":         {`"default_temperature":0,"default_presence_penalty":0`, num(0), num(0)},
		"lower limits": {`"default_temperature":0,"default_presence_penalty":-2`, num(0), num(-2)},
		"upper limits": {`"default_temperature":2,"default_presence_penalty":2`, num(2), num(2)},
		"temperature only": {
			fields: `"default_temperature":0.3`, temperature: num(0.3),
		},
		"presence penalty only": {
			fields: `"default_presence_penalty":-0.4`, presence: num(-0.4),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			entry := `"alias":"a","provider":"ollama","provider_model":"m",` +
				`"capabilities":["temperature","presence_penalty"]`
			if tc.fields != "" {
				entry += "," + tc.fields
			}
			c, err := Parse([]byte(`{"models":[{` + entry + `}]}`))
			if err != nil {
				t.Fatalf("Parse = %v, want it accepted", err)
			}
			e, _ := c.Lookup("a")
			if !sameValue(e.DefaultTemperature, tc.temperature) {
				t.Errorf("DefaultTemperature = %v, want %v", e.DefaultTemperature, tc.temperature)
			}
			if !sameValue(e.DefaultPresencePenalty, tc.presence) {
				t.Errorf("DefaultPresencePenalty = %v, want %v", e.DefaultPresencePenalty, tc.presence)
			}
		})
	}
}

// null counts as not set, so it needs no capability.
func TestParseNullDefaultsNeedNoCapability(t *testing.T) {
	data := `{"models":[{"alias":"a","provider":"ollama","provider_model":"m","default_temperature":null,` +
		`"default_presence_penalty":null}]}`
	if _, err := Parse([]byte(data)); err != nil {
		t.Errorf("Parse = %v, want it accepted", err)
	}
}

// LGW-89: a default out of range or without its capability stops the start, and the error
// names the entry and the field.
func TestParseDefaultsRejects(t *testing.T) {
	const both = `"capabilities":["temperature","presence_penalty"],`
	entry := func(fields string) string {
		return `{"models":[{"alias":"a","provider":"ollama","provider_model":"m",` + fields + `}]}`
	}
	const (
		temperatureRange = `models[0] "a": default_temperature must be between 0 and 2, got `
		presenceRange    = `models[0] "a": default_presence_penalty must be between -2 and 2, got `
		temperatureCap   = `models[0] "a": default_temperature needs the capability "temperature"`
		presenceCap      = `models[0] "a": default_presence_penalty needs the capability "presence_penalty"`
	)
	cases := map[string]struct {
		json string
		want []string
	}{
		"temperature 2.1":       {entry(both + `"default_temperature":2.1`), []string{temperatureRange + "2.1"}},
		"temperature -0.1":      {entry(both + `"default_temperature":-0.1`), []string{temperatureRange + "-0.1"}},
		"presence penalty 2.1":  {entry(both + `"default_presence_penalty":2.1`), []string{presenceRange + "2.1"}},
		"presence penalty -2.1": {entry(both + `"default_presence_penalty":-2.1`), []string{presenceRange + "-2.1"}},
		"temperature without its capability": {
			entry(`"capabilities":["presence_penalty"],"default_temperature":0`), []string{temperatureCap},
		},
		"presence penalty without its capability": {
			entry(`"capabilities":["temperature"],"default_presence_penalty":0`), []string{presenceCap},
		},
		"out of range and without the capability": {
			entry(`"default_temperature":2.1`), []string{temperatureRange + "2.1", temperatureCap},
		},
		"both fields wrong": {
			entry(`"default_temperature":3,"default_presence_penalty":-3`),
			[]string{temperatureRange + "3", temperatureCap, presenceRange + "-3", presenceCap},
		},
		"anthropic temperature": {
			anthropicJSON(`"default_max_output_tokens":100,"capabilities":["stop"],"default_temperature":0`),
			[]string{`models[0] "c": default_temperature needs the capability "temperature"`},
		},
		"anthropic presence penalty": {
			anthropicJSON(`"default_max_output_tokens":100,"capabilities":["stop"],"default_presence_penalty":0`),
			[]string{`models[0] "c": default_presence_penalty needs the capability "presence_penalty"`},
		},
		"temperature string":      {entry(both + `"default_temperature":"0"`), []string{"default_temperature"}},
		"presence penalty string": {entry(both + `"default_presence_penalty":"0"`), []string{"default_presence_penalty"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.json))
			if err == nil {
				t.Fatal("Parse succeeded, want an error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Parse = %v, want an error containing %q", err, want)
				}
			}
		})
	}
}

// LGW-89: only the embedded Ollama default-chat has defaults, 0 for both.
func TestEmbeddedDefaults(t *testing.T) {
	o, err := Load(ProviderOllama, "")
	if err != nil {
		t.Fatal(err)
	}
	e, ok := o.Lookup("default-chat")
	if !ok {
		t.Fatal("ollama catalog has no default-chat")
	}
	if e.DefaultTemperature == nil || *e.DefaultTemperature != 0 {
		t.Errorf("default_temperature = %v, want 0", e.DefaultTemperature)
	}
	if e.DefaultPresencePenalty == nil || *e.DefaultPresencePenalty != 0 {
		t.Errorf("default_presence_penalty = %v, want 0", e.DefaultPresencePenalty)
	}

	m, err := Load(ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	claude, err := AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range append(m.Models, claude...) {
		if e.DefaultTemperature != nil || e.DefaultPresencePenalty != nil {
			t.Errorf("%s has a default, want none", e.Alias)
		}
	}
}
