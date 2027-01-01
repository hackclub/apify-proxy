package proxy

import (
	"log/slog"
	"time"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
)

func testOptions(s *store.Store, c *apify.Client, log *slog.Logger) Options {
	return Options{Store: s, Client: c, Log: log, MaxBodyBytes: 1 << 20, SyncTimeout: 20 * time.Second, CacheTTL: 24 * time.Hour,
		Runs: &runs.Service{Store: s, Client: c, Log: log, RunMaxMicros: 5_000_000, PollEvery: 30 * time.Second,
			ReserveMicros: 200_000, MaxOpenPerKey: 25, MaxOpenPerAccount: 100,
			SettleDelays: []time.Duration{10 * time.Second, time.Hour, 24 * time.Hour}}}
}
