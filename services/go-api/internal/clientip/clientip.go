// Package clientip finds the client of a request for the rate limits, also behind trusted proxies.
package clientip

import (
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

const (
	forwardedForHeader = "X-Forwarded-For"
	// ipv6SiteBits is the part of an IPv6 address that one client cannot change freely.
	ipv6SiteBits = 64
)

// Resolver finds the client of a request.
type Resolver struct {
	trusted []netip.Prefix
}

// New returns a resolver that believes X-Forwarded-For of the proxies in trusted. Without one the
// header is ignored, because any client can send it.
func New(trusted []netip.Prefix) *Resolver {
	return &Resolver{trusted: trusted}
}

// Key is the key of the limits per client: an IPv4 address, or the /64 of an IPv6 address, because one
// client usually has a whole /64. Forwarded and X-Real-IP are ignored.
func (c *Resolver) Key(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	return key(c.client(normalize(peer), r.Header.Values(forwardedForHeader)))
}

// client walks X-Forwarded-For from the right, where the nearest proxy has written, and returns the
// first address that is not a trusted proxy. The part to the left of it can be forged. When an entry
// is not an address, or no entry is left, it is the last address before that.
func (c *Resolver) client(peer netip.Addr, forwardedFor []string) netip.Addr {
	client := peer
	if !c.isTrusted(peer) {
		return client
	}
	for _, entry := range slices.Backward(strings.Split(strings.Join(forwardedFor, ","), ",")) {
		addr, ok := parseEntry(strings.TrimSpace(entry))
		if !ok {
			break
		}
		client = addr
		if !c.isTrusted(addr) {
			break
		}
	}
	return client
}

func (c *Resolver) isTrusted(addr netip.Addr) bool {
	return slices.ContainsFunc(c.trusted, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// parseEntry reads an address, also in brackets or with a port: some proxies write them.
func parseEntry(entry string) (netip.Addr, bool) {
	if addrPort, err := netip.ParseAddrPort(entry); err == nil {
		return normalize(addrPort.Addr()), true
	}
	if inner, ok := strings.CutPrefix(entry, "["); ok {
		if inner, ok = strings.CutSuffix(inner, "]"); ok {
			entry = inner
		}
	}
	addr, err := netip.ParseAddr(entry)
	return normalize(addr), err == nil
}

// normalize returns an IPv4-mapped address as IPv4, and drops the zone, which no prefix contains.
func normalize(addr netip.Addr) netip.Addr {
	return addr.Unmap().WithZone("")
}

func key(addr netip.Addr) string {
	if addr.Is4() {
		return addr.String()
	}
	// No error: every IPv6 address has 64 bits.
	return netip.PrefixFrom(addr, ipv6SiteBits).Masked().String()
}
