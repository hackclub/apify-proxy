package tokens

import (
	"sync"
	"time"
)

const (
	// Each network may make a burst of requests, and then one every refill.
	burst  = 10
	refill = 30 * time.Second
	// maxNetworks bounds the memory for networks.
	maxNetworks = 10_000
)

// limiter slows down each network. It is per process and only makes floods
// expensive; the limits that hold are those in the database.
type limiter struct {
	mu sync.Mutex
	// free is when a network has its whole burst again.
	free map[string]time.Time
}

func (l *limiter) allow(network string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.free) >= maxNetworks {
		// Turning everybody away would be worse than forgetting.
		clear(l.free)
	}
	t := l.free[network]
	if t.Before(now) {
		t = now
	}
	if t = t.Add(refill); t.Sub(now) > burst*refill {
		return false
	}
	if l.free == nil {
		l.free = map[string]time.Time{}
	}
	l.free[network] = t
	return true
}
