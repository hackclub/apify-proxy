package proxy

import (
	"log/slog"

	"apify-proxy/internal/apify"
	"apify-proxy/internal/store"
)

func testOptions(s *store.Store, c *apify.Client, log *slog.Logger) Options {
	return Options{Store: s, Client: c, Log: log, MaxBodyBytes: 1 << 20}
}
