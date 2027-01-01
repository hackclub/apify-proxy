package tokens

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// Each address may make a burst of requests, and then one every refill.
	burst  = 10
	refill = 30 * time.Second
	// maxAddresses bounds the memory for addresses.
	maxAddresses = 10_000
)

// limiter slows down each address. It is per process and only makes floods
// expensive; the limit that holds is the one in the database.
type limiter struct {
	mu sync.Mutex
	// free is when an address has its whole burst again.
	free map[string]time.Time
}

func (l *limiter) allow(address string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.free) >= maxAddresses {
		// Turning everybody away would be worse than forgetting.
		clear(l.free)
	}
	t := l.free[address]
	if t.Before(now) {
		t = now
	}
	if t = t.Add(refill); t.Sub(now) > burst*refill {
		return false
	}
	if l.free == nil {
		l.free = map[string]time.Time{}
	}
	l.free[address] = t
	return true
}

// Address says who sent a request. Behind a proxy on a private network, that
// is the last address the proxy added, which a client cannot choose.
func Address(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsPrivate() || ip.IsLoopback()) {
		all := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if last := net.ParseIP(strings.TrimSpace(all[len(all)-1])); last != nil {
			host = last.String()
		}
	}
	// One person can have a whole /64 of IPv6.
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return host
}
