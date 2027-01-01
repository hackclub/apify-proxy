// Command server runs the proxy, its admin site and its background jobs.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hackclub/apify-proxy/internal/app"
	"github.com/hackclub/apify-proxy/internal/config"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		os.Exit(1)
	}
}

// Container platforms usually kill a process 30 seconds after the stop signal.
// Both steps together must leave some of that time.
const (
	// linger is how long new requests are still accepted after a stop signal,
	// because load balancers need a moment to notice it.
	linger = 3 * time.Second
	// drain is how long open requests may then take to finish.
	drain = 20 * time.Second
)

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid settings:\n%w", err)
	}
	log := logx.New(os.Stdout, cfg.LogLevel, cfg.Secrets()...)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, func() {
		log.Info("stopping")
		stop() // A second signal ends the process at once.
	})
	s, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := prepare(ctx, s, cfg.MigrateOnStart, log); err != nil {
		return err
	}
	a, err := app.New(cfg, s, log)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		// No write timeout: logs and datasets can stream for a long time.
	}
	l, err := new(net.ListenConfig).Listen(ctx, "tcp", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	wg.Go(func() { a.Work(ctx) })
	log.Info("listening", "port", cfg.Port, "billing_enabled", cfg.BillingEnabled)
	err = serve(ctx, srv, l, linger, drain)
	stop()
	wg.Wait()
	return err
}

// prepare makes sure that the schema fits this version.
func prepare(ctx context.Context, s *store.Store, migrate bool, log *slog.Logger) error {
	if migrate {
		applied, err := s.Migrate(ctx)
		if err != nil {
			return err
		}
		if len(applied) > 0 {
			log.Info("migrated the database", "versions", applied)
		}
		return nil
	}
	pending, err := s.Pending(ctx)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("the database needs migrations (%s); run the migrate command first or set MIGRATE_ON_START=true", strings.Join(pending, ", "))
	}
	return nil
}

// serve answers requests until ctx ends. Then it accepts new ones for linger
// and gives the open ones drain to finish.
func serve(ctx context.Context, srv *http.Server, l net.Listener, linger, drain time.Duration) error {
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-failed:
		return err
	case <-time.After(linger):
	}
	limit, cancel := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer cancel()
	if srv.Shutdown(limit) != nil {
		// A stream is still open. Recorded work continues after a restart.
		return srv.Close()
	}
	return nil
}
