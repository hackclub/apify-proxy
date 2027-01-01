// Command server runs the proxy, its admin site and its background jobs.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// drain is how long open requests may take to finish after a stop signal.
const drain = 30 * time.Second

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid settings:\n%w", err)
	}
	log := logx.New(os.Stdout, cfg.LogLevel, cfg.Secrets()...)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer s.Close()
	pending, err := s.Pending(ctx)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("the database needs migrations (%s); run the migrate command first", strings.Join(pending, ", "))
	}
	a, err := app.New(cfg, s, log)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.Port),
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		// No write timeout: logs and datasets can stream for a long time.
	}
	var wg sync.WaitGroup
	wg.Go(func() { a.Work(ctx) })
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("listening", "port", cfg.Port, "billing_enabled", cfg.BillingEnabled)
	select {
	case err = <-failed:
		stop()
	case <-ctx.Done():
		log.Info("stopping")
		quiet, cancel := context.WithTimeout(context.Background(), drain)
		defer cancel()
		if err = srv.Shutdown(quiet); err != nil {
			// A stream is still open. Recorded work continues after a restart.
			err = srv.Close()
		}
	}
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
