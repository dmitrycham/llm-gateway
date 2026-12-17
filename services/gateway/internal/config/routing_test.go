package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
)

// The routing threshold and the internal data policy (LGW-58).
func TestRoutingSettings(t *testing.T) {
	const threshold, localOnly, providers = "GATEWAY_ROUTING_THRESHOLD_CHARS",
		"GATEWAY_INTERNAL_LOCAL_ONLY", "GATEWAY_INTERNAL_ALLOWED_PROVIDERS"
	cases := map[string]struct {
		env       map[string]string
		threshold int
		policy    catalog.Policy
		wantErr   string // the variable the error names; "" means no error
	}{
		"defaults":            {threshold: 12000},
		"lowest threshold":    {env: map[string]string{threshold: "1"}, threshold: 1},
		"highest threshold":   {env: map[string]string{threshold: "100000000"}, threshold: 100000000},
		"threshold zero":      {env: map[string]string{threshold: "0"}, wantErr: threshold},
		"threshold negative":  {env: map[string]string{threshold: "-1"}, wantErr: threshold},
		"threshold too large": {env: map[string]string{threshold: "100000001"}, wantErr: threshold},
		"threshold not a number": {
			env: map[string]string{threshold: "12k"}, wantErr: threshold,
		},
		"local only": {
			env: map[string]string{localOnly: "true"}, threshold: 12000, policy: catalog.Policy{LocalOnly: true},
		},
		"local only false": {env: map[string]string{localOnly: "false"}, threshold: 12000},
		"local only invalid": {
			env: map[string]string{localOnly: "yes please"}, wantErr: localOnly,
		},
		"allowed providers": {
			env: map[string]string{providers: " Ollama , anthropic"}, threshold: 12000,
			policy: catalog.Policy{AllowedProviders: []string{"ollama", "anthropic"}},
		},
		"blank providers allow all": {env: map[string]string{providers: "  "}, threshold: 12000},
		"unknown provider":          {env: map[string]string{providers: "ollama,google"}, wantErr: providers},
		"empty provider item":       {env: map[string]string{providers: "ollama,"}, wantErr: providers},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(tc.env))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load() = %v, want an error naming %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() = %v", err)
			}
			if cfg.RoutingThresholdChars != tc.threshold || !reflect.DeepEqual(cfg.InternalPolicy, tc.policy) {
				t.Errorf("threshold %d, policy %+v; want %d, %+v",
					cfg.RoutingThresholdChars, cfg.InternalPolicy, tc.threshold, tc.policy)
			}
		})
	}
}

func TestRoutingErrorsReportedTogether(t *testing.T) {
	_, err := Load(env(map[string]string{
		"LLM_PROVIDER":                       "openai",
		"GATEWAY_ROUTING_THRESHOLD_CHARS":    "0",
		"GATEWAY_INTERNAL_LOCAL_ONLY":        "maybe",
		"GATEWAY_INTERNAL_ALLOWED_PROVIDERS": "nope",
	}))
	if err == nil {
		t.Fatal("Load accepted invalid values")
	}
	for _, name := range []string{
		"LLM_PROVIDER", "GATEWAY_ROUTING_THRESHOLD_CHARS", "GATEWAY_INTERNAL_LOCAL_ONLY",
		"GATEWAY_INTERNAL_ALLOWED_PROVIDERS",
	} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error lacks %s: %v", name, err)
		}
	}
}
