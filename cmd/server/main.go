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
// All steps together must leave some of that time.
const (
	// linger is how long new requests are still accepted after a stop signal,
	// because load balancers need a moment to notice it.
	linger = 3 * time.Second
	// drain is how long open requests and background work may then take.
	drain = 17 * time.Second
	// settle is how long it may take to record what was cut off after that.
	settle = 5 * time.Second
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
	finished := true
	defer func() {
		// Closing waits for every connection, so it could take forever.
		if finished {
			s.Close()
		}
	}()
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
	log.Info("listening", "port", cfg.Port, "billing_enabled", cfg.BillingEnabled)
	finished, err = operate(ctx, srv, l, a, limits{linger, drain, settle})
	if !finished {
		log.Warn("stopped before all work was recorded; the next start recovers it")
	}
	return err
}

// limits say how long each step of stopping may take.
type limits struct{ linger, drain, settle time.Duration }

// worker does the background work.
type worker interface {
	// Work runs jobs until ctx ends.
	Work(ctx context.Context)
	// End cuts work that outlived ctx, and Wait waits until it is recorded.
	End()
	Wait(ctx context.Context) bool
}

// operate serves and works until ctx ends. It then returns within the limits,
// and reports whether all work had finished.
func operate(ctx context.Context, srv *http.Server, l net.Listener, w worker, t limits) (finished bool, err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	last, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	// One clock for everything, started by the signal.
	context.AfterFunc(ctx, func() {
		time.AfterFunc(t.linger+t.drain, w.End)
		time.AfterFunc(t.linger+t.drain+t.settle, cancel)
	})
	worked := make(chan struct{})
	go func() { w.Work(ctx); close(worked) }()
	err = serve(ctx, srv, l, t.linger, t.drain)
	stop()
	select {
	case <-worked:
		return w.Wait(last), err
	case <-last.Done():
		return false, err
	}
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
