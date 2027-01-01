// Package network says which network a request comes from, so that limits for
// strangers hold for all the addresses that one of them can use.
package network

import (
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
)

// ipv6Bits is how much of an IPv6 address names a network. Providers give one
// customer up to a /48, which has 65536 networks of the usual size /64.
const ipv6Bits = 48

// unknown is the network of everybody whose address cannot be read.
const unknown = "unknown"

// shared is where providers put the peers of their customers (RFC 6598).
var shared = netip.MustParsePrefix("100.64.0.0/10")

// Finder finds the network of a client.
type Finder struct {
	// Header is where trusted proxies write the client's address. Each may
	// add one at the end of a list. Empty means that no header counts.
	Header string
	// Proxies are the peers whose header counts. Anybody else could have made
	// it up.
	Proxies []netip.Prefix
	Log     *slog.Logger

	warning sync.Once
}

// Of returns the network of the client that sent a request: an IPv4 address,
// or a /48 of IPv6.
func (f *Finder) Of(r *http.Request) string {
	a := f.client(r)
	switch {
	case !a.IsValid():
		return unknown
	case a.Is4():
		return a.String()
	}
	return netip.PrefixFrom(a, ipv6Bits).Masked().String()
}

// client returns the address of the client, as far as somebody trusted knows
// it. It goes back from the peer through the addresses that proxies added, up
// to the first one that is no proxy. What is before that came from the client.
func (f *Finder) client(r *http.Request) netip.Addr {
	at := parse(r.RemoteAddr)
	if !f.trusts(at) {
		if (at.IsPrivate() || at.IsLoopback() || shared.Contains(at)) && (r.Header.Get("X-Forwarded-For") != "" || f.Header != "" && r.Header.Get(f.Header) != "") {
			f.warn("a reverse proxy that is not in TRUSTED_PROXIES sent a client address, so all its clients count as one network; set CLIENT_IP_HEADER and TRUSTED_PROXIES", at)
		}
		return at
	}
	rest := strings.Join(r.Header.Values(f.Header), ",")
	if rest == "" {
		f.warn("a proxy in TRUSTED_PROXIES did not send CLIENT_IP_HEADER, so all its clients count as one network", at)
	}
	for more := true; more && f.trusts(at); {
		var last string
		if i := strings.LastIndexByte(rest, ','); i >= 0 {
			rest, last = rest[:i], rest[i+1:]
		} else {
			last, more = rest, false
		}
		next := parse(strings.TrimSpace(last))
		if !next.IsValid() {
			break // Nobody knows who sent it to this proxy.
		}
		at = next
	}
	return at
}

func (f *Finder) trusts(a netip.Addr) bool {
	if f.Header == "" || !a.IsValid() {
		return false
	}
	for _, p := range f.Proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// warn logs a likely mistake in the settings, once.
func (f *Finder) warn(problem string, peer netip.Addr) {
	f.warning.Do(func() { f.Log.Warn(problem, "peer", peer.String()) })
}

// parse reads an address with or without a port. IPv4 has one form, and the
// zone of a local address does not matter.
func parse(s string) netip.Addr {
	a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"))
	if err != nil {
		p, err := netip.ParseAddrPort(s)
		if err != nil {
			return netip.Addr{}
		}
		a = p.Addr()
	}
	return a.Unmap().WithZone("")
}
