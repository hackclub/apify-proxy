package network

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func finder(proxies ...string) *Finder {
	f := &Finder{Header: "X-Forwarded-For", Log: slog.New(slog.DiscardHandler)}
	for _, p := range proxies {
		f.Proxies = append(f.Proxies, netip.MustParsePrefix(p))
	}
	return f
}

func TestGroups(t *testing.T) {
	f := &Finder{Log: slog.New(slog.DiscardHandler)}
	for peer, want := range map[string]string{
		"203.0.113.5:1234":                         "203.0.113.5",
		"203.0.113.5":                              "203.0.113.5",
		"[::ffff:203.0.113.5]:1234":                "203.0.113.5",
		"[2001:db8:1::1]:1234":                     "2001:db8:1::/48",
		"2001:db8:1:ffff:ffff:ffff:ffff:ffff":      "2001:db8:1::/48",
		"[2001:db8:2::]:1":                         "2001:db8:2::/48",
		"[2001:db8:0:ffff:ffff:ffff:ffff:ffff]:80": "2001:db8::/48",
		"[fe80::1%eth0]:1234":                      "fe80::/48",
		"":                                         unknown,
		"@":                                        unknown,
		"proxy.example.com:80":                     unknown,
	} {
		if got := f.Of(&http.Request{RemoteAddr: peer, Header: http.Header{"X-Forwarded-For": {"198.51.100.1"}}}); got != want {
			t.Errorf("%q is in %q, want %q", peer, got, want)
		}
	}
}

func TestHeader(t *testing.T) {
	f := finder("10.0.0.0/8", "2001:db8:ffff::/48", "fe80::/10")
	for name, c := range map[string]struct {
		peer   string
		values []string
		want   string
	}{
		"one address":             {"10.0.0.1:1", []string{"203.0.113.5"}, "203.0.113.5"},
		"a made-up address first": {"10.0.0.1:1", []string{"198.51.100.1, 203.0.113.5"}, "203.0.113.5"},
		"a made-up proxy first":   {"10.0.0.1:1", []string{"10.0.0.9, 203.0.113.5"}, "203.0.113.5"},
		"several lines":           {"10.0.0.1:1", []string{"198.51.100.1", "203.0.113.5"}, "203.0.113.5"},
		"several proxies":         {"10.0.0.1:1", []string{"198.51.100.1, 203.0.113.5 ,10.0.0.3", "10.0.0.2"}, "203.0.113.5"},
		"only proxies":            {"10.0.0.1:1", []string{"10.0.0.3, 10.0.0.2"}, "10.0.0.3"},
		"with ports":              {"10.0.0.1:1", []string{"203.0.113.5:4711"}, "203.0.113.5"},
		"IPv6":                    {"[2001:db8:ffff::1]:1", []string{"2001:db8:1:2::3"}, "2001:db8:1::/48"},
		"IPv6 in brackets":        {"10.0.0.1:1", []string{"[2001:db8:1:2::3]"}, "2001:db8:1::/48"},
		"IPv6 with a port":        {"10.0.0.1:1", []string{"[2001:db8:1:2::3]:4711"}, "2001:db8:1::/48"},
		"IPv4 as IPv6":            {"[::ffff:10.0.0.1]:1", []string{"::ffff:203.0.113.5"}, "203.0.113.5"},
		"a peer with a zone":      {"[fe80::1%eth0]:1", []string{"203.0.113.5"}, "203.0.113.5"},
		"another peer":            {"203.0.113.9:1", []string{"198.51.100.1"}, "203.0.113.9"},
		"no peer":                 {"", []string{"198.51.100.1"}, unknown},
		// What a proxy did not understand says nothing about what is before.
		"no header":        {"10.0.0.1:1", nil, "10.0.0.1"},
		"empty":            {"10.0.0.1:1", []string{""}, "10.0.0.1"},
		"nonsense":         {"10.0.0.1:1", []string{"198.51.100.1, unknown"}, "10.0.0.1"},
		"nonsense before":  {"10.0.0.1:1", []string{"198.51.100.1, unknown, 10.0.0.2"}, "10.0.0.2"},
		"empty at the end": {"10.0.0.1:1", []string{"198.51.100.1,"}, "10.0.0.1"},
		"long":             {"10.0.0.1:1", []string{strings.Repeat("10.0.0.2,", 50_000) + "203.0.113.5"}, "203.0.113.5"},
	} {
		if got := f.Of(&http.Request{RemoteAddr: c.peer, Header: http.Header{"X-Forwarded-For": c.values}}); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// Only a peer that looks like a reverse proxy is worth a warning, or strangers
// could cause one.
func TestWarnings(t *testing.T) {
	for name, c := range map[string]struct {
		header, peer, sent string
		want               bool
	}{
		"no settings":             {"", "10.0.0.1:1", "X-Forwarded-For", true},
		"no settings, shared":     {"", "100.64.0.1:1", "X-Forwarded-For", true},
		"no settings, direct":     {"", "10.0.0.1:1", "", false},
		"a stranger":              {"", "203.0.113.9:1", "X-Forwarded-For", false},
		"a proxy not in the list": {"X-Client-Example", "10.9.0.1:1", "X-Client-Example", true},
		"a stranger with it":      {"X-Client-Example", "203.0.113.9:1", "X-Client-Example", false},
		"good":                    {"X-Client-Example", "10.0.0.1:1", "X-Client-Example", false},
		"another header":          {"X-Client-Example", "10.0.0.1:1", "X-Forwarded-For", true},
	} {
		var logs bytes.Buffer
		f := &Finder{Header: c.header, Log: slog.New(slog.NewTextHandler(&logs, nil))}
		if c.header != "" {
			f.Proxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16")}
		}
		r := &http.Request{RemoteAddr: c.peer, Header: http.Header{}}
		if c.sent != "" {
			r.Header.Set(c.sent, "198.51.100.1")
		}
		f.Of(r)
		f.Of(r)
		if n := strings.Count(logs.String(), "level=WARN"); (n == 1) != c.want || n > 1 || strings.Contains(logs.String(), "198.51.100.1") {
			t.Errorf("%s: %s", name, &logs)
		}
	}
}
