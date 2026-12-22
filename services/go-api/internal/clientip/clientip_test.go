package clientip_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
)

func keyOf(t *testing.T, r *clientip.Resolver, remoteAddr string, header http.Header) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	req.RemoteAddr = remoteAddr
	for name, values := range header {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	return r.Key(req)
}

func TestKeyWithoutTrustedProxies(t *testing.T) {
	cases := []struct{ name, remoteAddr, want string }{
		{"IPv4", "192.0.2.1:1234", "192.0.2.1"},
		{"IPv4-mapped", "[::ffff:192.0.2.1]:1", "192.0.2.1"},
		{"IPv6 as /64", "[2001:db8:1:2:3:4:5:6]:1", "2001:db8:1:2::/64"},
		{"IPv6 with a zone", "[fe80::1%eth0]:1", "fe80::/64"},
		{"without a port", "192.0.2.1", "192.0.2.1"},
		{"not an address", "pipe", "pipe"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{
				"X-Forwarded-For": {"203.0.113.9"},
				"X-Real-Ip":       {"203.0.113.9"},
				"Forwarded":       {"for=203.0.113.9"},
			}
			if got := keyOf(t, clientip.New(nil), tc.remoteAddr, header); got != tc.want {
				t.Errorf("Key() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyBehindTrustedProxies(t *testing.T) {
	resolver := clientip.New([]netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.168.1.1/32"),
		netip.MustParsePrefix("fd00::/8"),
	})
	const proxy = "10.0.0.1:443"
	cases := []struct {
		name, remoteAddr string
		forwarded        []string
		want             string
	}{
		{"one entry", proxy, []string{"203.0.113.5"}, "203.0.113.5"},
		{"several entries", proxy, []string{"198.51.100.1, 203.0.113.5"}, "203.0.113.5"},
		{"a forged left part", proxy, []string{"1.2.3.4, evil, 203.0.113.5"}, "203.0.113.5"},
		{"several headers", proxy, []string{"1.2.3.4", "203.0.113.5", "10.0.0.2"}, "203.0.113.5"},
		{"proxies in the chain", proxy, []string{"1.2.3.4, 203.0.113.5, 192.168.1.1, 10.9.9.9"}, "203.0.113.5"},
		{"without spaces", proxy, []string{"203.0.113.5,10.0.0.2"}, "203.0.113.5"},
		{"IPv4 with a port", proxy, []string{"203.0.113.5:8123"}, "203.0.113.5"},
		{"IPv6", proxy, []string{"2001:db8:1:2::9"}, "2001:db8:1:2::/64"},
		{"IPv6 in brackets", proxy, []string{"[2001:db8:1:2::9]"}, "2001:db8:1:2::/64"},
		{"IPv6 with a port", proxy, []string{"[2001:db8:1:2::9]:80"}, "2001:db8:1:2::/64"},
		{"IPv4-mapped entry", proxy, []string{"::ffff:203.0.113.5"}, "203.0.113.5"},
		{"IPv4-mapped proxy in the chain", proxy, []string{"203.0.113.5, ::ffff:10.0.0.2"}, "203.0.113.5"},
		{"IPv4-mapped peer", "[::ffff:10.0.0.1]:1", []string{"203.0.113.5"}, "203.0.113.5"},
		{"IPv6 proxy", "[fd00::1]:1", []string{"203.0.113.5"}, "203.0.113.5"},
		{"a broken entry", proxy, []string{"203.0.113.5, junk"}, "10.0.0.1"},
		{"a broken entry behind a proxy", proxy, []string{"203.0.113.5, junk, 10.0.0.2"}, "10.0.0.2"},
		{"an empty last entry", proxy, []string{"203.0.113.5,"}, "10.0.0.1"},
		{"only trusted entries", proxy, []string{"10.0.0.3, 10.0.0.2"}, "10.0.0.3"},
		{"an empty header", proxy, []string{""}, "10.0.0.1"},
		{"no header", proxy, nil, "10.0.0.1"},
		{"a peer that is not trusted", "203.0.113.77:1", []string{"198.51.100.1"}, "203.0.113.77"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			if tc.forwarded != nil {
				header["X-Forwarded-For"] = tc.forwarded
			}
			if got := keyOf(t, resolver, tc.remoteAddr, header); got != tc.want {
				t.Errorf("Key() = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("the other headers are ignored", func(t *testing.T) {
		header := http.Header{"X-Real-Ip": {"203.0.113.9"}, "Forwarded": {"for=203.0.113.9"}}
		if got := keyOf(t, resolver, proxy, header); got != "10.0.0.1" {
			t.Errorf("Key() = %q, want the peer", got)
		}
	})
}
