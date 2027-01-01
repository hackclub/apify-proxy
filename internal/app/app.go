// Package app wires the service together.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/hackclub/apify-proxy/internal/admin"
	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/config"
	"github.com/hackclub/apify-proxy/internal/grace"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/proxy"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
)

// App is the whole service except its listener.
type App struct {
	cfg     *config.Config
	store   *store.Store
	log     *slog.Logger
	grace   *grace.Group
	runs    *runs.Service
	billing *billing.Billing
	handler http.Handler
}

// pollEvery is how often a running run is read.
const pollEvery = 30 * time.Second

// New builds the service.
func New(cfg *config.Config, s *store.Store, log *slog.Logger) (*App, error) {
	client, err := apify.New(cfg.ApifyBaseURL, cfg.ApifyToken)
	if err != nil {
		return nil, err
	}
	box, err := secret.NewBox(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	a := &App{cfg: cfg, store: s, log: log, grace: grace.New()}
	a.runs = &runs.Service{Store: s, Client: client, Log: log, RunMaxMicros: cfg.DefaultRunMaxMicros, SettleDelays: cfg.SettleDelays, PollEvery: pollEvery, Grace: a.grace}
	a.billing = &billing.Billing{
		Store: s, Box: box, Log: log, Enabled: cfg.BillingEnabled, ParentOrg: cfg.HCBParentOrgID,
		HCB: &hcb.Client{Base: cfg.HCBBaseURL, ClientID: cfg.HCBClientID, ClientSecret: cfg.HCBClientSecret,
			RedirectURL: cfg.PublicURL + "/oauth/hcb/callback", HTTP: &http.Client{Timeout: 30 * time.Second}},
		MinCents: cfg.BillingMinCents, Interval: cfg.BillingInterval, Window: cfg.ReconcileWindow, Grace: a.grace,
	}
	api := proxy.New(proxy.Options{
		Store: s, Client: client, Log: log, Runs: a.runs, CacheTTL: cfg.CacheDefaultTTL, MaxBodyBytes: cfg.MaxBodyBytes,
		SyncTimeout: cfg.SyncTimeout, AllowFullPermissionActors: cfg.AllowFullPermissionActors,
	})
	mux := http.NewServeMux()
	mux.Handle("/v2/", api)
	mux.Handle("/admin/", admin.New(admin.Options{
		Store: s, Client: client, Runs: a.runs, Billing: a.billing, Log: log, Username: cfg.AdminUsername, Password: cfg.AdminPassword,
		DefaultSpendLimitMicros: cfg.DefaultSpendLimitMicros, DefaultRunMaxMicros: cfg.DefaultRunMaxMicros,
	}))
	mux.HandleFunc("GET /oauth/hcb/callback", a.callback)
	mux.HandleFunc("GET /health", a.health)
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "This is an Apify proxy. Use it as the base URL of an Apify client.")
	})
	a.handler = logx.Requests(log, mux)
	return a, nil
}

// End cuts requests to Apify and HCB that outlived their callers. What is not
// known yet is recorded as uncertain and looked up after the next start.
func (a *App) End() { a.grace.End() }

// Wait returns true once that work is recorded, or false when ctx ends first.
func (a *App) Wait(ctx context.Context) bool { return a.grace.Wait(ctx) }

// Handler serves every route.
func (a *App) Handler() http.Handler { return a.handler }

func (a *App) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	status, state := http.StatusOK, "ok"
	if err := a.store.Pool.Ping(ctx); err != nil {
		a.log.Error("health check failed", "err", err)
		status, state = http.StatusServiceUnavailable, "database unavailable"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": state})
}

// callback ends the OAuth flow. It is public, because the person who owns an
// organization need not be an operator. The one-time state protects it.
func (a *App) callback(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	page := func(status int, title, text string) {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<!doctype html><html lang=\"en\"><title>%s</title><h1>%[1]s</h1><p>%s</p></html>", html.EscapeString(title), html.EscapeString(text))
	}
	q := r.URL.Query()
	if q.Get("code") == "" || q.Get("state") == "" {
		page(http.StatusBadRequest, "Not connected", "HCB did not approve the connection. Ask for a new link to try again.")
		return
	}
	names, err := a.billing.FinishLink(r.Context(), q.Get("state"), q.Get("code"))
	switch {
	case err == nil:
		page(http.StatusOK, "Connected", "Connected to "+strings.Join(names, ", ")+". You can close this page.")
	case errors.Is(err, billing.ErrBadState), errors.Is(err, billing.ErrWrongOrg), errors.Is(err, billing.ErrScopes):
		page(http.StatusBadRequest, "Not connected", err.Error()+".")
	default:
		a.log.Error("HCB connection failed", "err", err)
		page(http.StatusBadGateway, "Not connected", "HCB could not be reached. Ask for a new link and try again.")
	}
}

// billingTick is the longest pause between two looks at due transfers.
const billingTick = time.Minute

// Work runs the background jobs until ctx ends. Every job is safe to run in
// several processes at once and continues where a crash left off.
func (a *App) Work(ctx context.Context) {
	var wg sync.WaitGroup
	job := func(name string, every time.Duration, f func(context.Context) error) {
		wg.Go(func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				if err := a.guard(ctx, f); err != nil && ctx.Err() == nil {
					a.log.Error("background job failed; it will run again", "job", name, "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		})
	}
	job("check runs", a.cfg.WorkerInterval, func(ctx context.Context) error {
		_, err := a.runs.CheckDue(ctx)
		return err
	})
	job("reconcile runs", a.cfg.RunReconcileInterval, a.runs.Reconcile)
	job("clean up", 10*time.Minute, a.cleanUp)
	job("billing", min(a.cfg.BillingInterval, billingTick), func(ctx context.Context) error {
		err := a.billing.Reconcile(ctx)
		if a.cfg.BillingEnabled {
			_, sweepErr := a.billing.Sweep(ctx, false)
			err = errors.Join(err, sweepErr)
		}
		return err
	})
	wg.Wait()
}

func (a *App) guard(ctx context.Context, f func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			a.log.Error("background job panicked", "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return f(ctx)
}

func (a *App) cleanUp(ctx context.Context) error {
	var errs []error
	for _, sql := range []string{
		"DELETE FROM cache_entries WHERE state = 'dead' AND created_at < now() - interval '1 day'",
		"DELETE FROM resource_grants WHERE expires_at < now()",
	} {
		_, err := a.store.Pool.Exec(ctx, sql)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
