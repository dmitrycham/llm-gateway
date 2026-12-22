package config_test

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
)

func TestRateLimitSettings(t *testing.T) {
	cases := []struct {
		name string
		get  func(config.Config) int
		high int
	}{
		{"GO_API_SESSIONS_PER_MINUTE", func(c config.Config) int { return c.SessionsPerMinute }, 10_000},
		{"GO_API_SESSIONS_PER_DAY", func(c config.Config) int { return c.SessionsPerDay }, 100_000},
		{"GO_API_MESSAGES_PER_MINUTE", func(c config.Config) int { return c.MessagesPerMinute }, 10_000},
		{"GO_API_MESSAGES_PER_HOUR", func(c config.Config) int { return c.MessagesPerHour }, 100_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, want := range []int{1, tc.high} {
				cfg, err := config.Load(env(map[string]string{tc.name: strconv.Itoa(want)}))
				if err != nil || tc.get(cfg) != want {
					t.Errorf("%d: got %d, %v", want, tc.get(cfg), err)
				}
			}
			for _, bad := range []string{"0", "-1", strconv.Itoa(tc.high + 1), "1.5", "ten", " 5"} {
				_, err := config.Load(env(map[string]string{tc.name: bad}))
				if err == nil || !strings.Contains(err.Error(), tc.name) {
					t.Errorf("%q: error = %v, want one that names %s", bad, err, tc.name)
				}
			}
		})
	}
}

func TestTrustedProxies(t *testing.T) {
	cases := []struct {
		name, value string
		want        []string
	}{
		{"unset", "", nil},
		{"only spaces", "  ", nil},
		{"a range", "10.0.0.0/8", []string{"10.0.0.0/8"}},
		{"a single IPv4 address", "192.0.2.1", []string{"192.0.2.1/32"}},
		{"a single IPv6 address", "2001:db8::1", []string{"2001:db8::1/128"}},
		{
			"spaces in the list", " 10.0.0.0/8 ,  fd00::/8,192.0.2.1 ",
			[]string{"10.0.0.0/8", "fd00::/8", "192.0.2.1/32"},
		},
		{"host bits are cut", "10.1.2.3/8", []string{"10.0.0.0/8"}},
		{"IPv4-mapped address", "::ffff:192.0.2.1", []string{"192.0.2.1/32"}},
		{"IPv4-mapped range", "::ffff:10.0.0.0/104", []string{"10.0.0.0/8"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load(env(map[string]string{"GO_API_TRUSTED_PROXIES": tc.value}))
			if err != nil {
				t.Fatal(err)
			}
			var want []netip.Prefix
			for _, p := range tc.want {
				want = append(want, netip.MustParsePrefix(p))
			}
			if !slices.Equal(cfg.TrustedProxies, want) {
				t.Errorf("TrustedProxies = %v, want %v", cfg.TrustedProxies, want)
			}
		})
	}
}

func TestTrustedProxiesInvalid(t *testing.T) {
	cases := []struct{ name, value string }{
		{"a host name", "proxy.local"},
		{"with a port", "10.0.0.1:80"},
		{"with a zone", "fe80::1%eth0"},
		{"bits out of range", "10.0.0.0/33"},
		{"an empty entry", "10.0.0.1,,10.0.0.2"},
		{"a trailing comma", "10.0.0.1,"},
		{"spaces instead of commas", "10.0.0.1 10.0.0.2"},
		{"every IPv4 client", "0.0.0.0/0"},
		{"every IPv6 client", "::/0"},
		{"every client behind a good entry", "10.0.0.0/8,0.0.0.0/0"},
		{"any address with 0 bits", "10.0.0.1/0"},
		{"every mapped IPv4 client", "::ffff:0:0/96"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Load(env(map[string]string{"GO_API_TRUSTED_PROXIES": tc.value}))
			if err == nil || !strings.Contains(err.Error(), "GO_API_TRUSTED_PROXIES") {
				t.Errorf("error = %v, want one that names the variable", err)
			}
		})
	}
}

func TestRateLimitSettingsAreLogged(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{"GO_API_TRUSTED_PROXIES": "10.0.0.0/8"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"sessions_per_minute=5", "sessions_per_day=30", "messages_per_minute=10", "messages_per_hour=60",
		"trusted_proxies=[10.0.0.0/8]",
	} {
		if !strings.Contains(cfg.String(), want) {
			t.Errorf("String() = %s, want %s", cfg.String(), want)
		}
	}
}
