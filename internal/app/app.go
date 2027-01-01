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
	"github.com/hackclub/apify-proxy/internal/approve"
	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/config"
	"github.com/hackclub/apify-proxy/internal/grace"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/mcp"
	"github.com/hackclub/apify-proxy/internal/network"
	"github.com/hackclub/apify-proxy/internal/proxy"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

// App is the whole service except its listener.
type App struct {
	cfg     *config.Config
	store   *store.Store
	log     *slog.Logger
	grace   *grace.Group
	runs    *runs.Service
	billing *billing.Billing
	tokens  *tokens.Service
	handler http.Handler
}

// pollEvery is how often a running run is read.
const pollEvery = 30 * time.Second

// New builds the service.
func New(cfg *config.Config, s *store.Store, log *slog.Logger) (*App, error) {
	client, err := apify.New(cfg.ApifyBaseURL, cfg.ApifyToken, cfg.ApifyRunToken)
	if err != nil {
		return nil, err
	}
	box, err := secret.NewBox(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	a := &App{cfg: cfg, store: s, log: log, grace: grace.New()}
	a.runs = &runs.Service{Store: s, Client: client, Log: log, RunMaxMicros: cfg.DefaultRunMaxMicros, SettleDelays: cfg.SettleDelays, PollEvery: pollEvery, Grace: a.grace,
		WorkerEvery: cfg.WorkerInterval, ReserveMicros: cfg.RunReserveMicros, MaxOpenPerKey: cfg.MaxOpenRunsPerKey, MaxOpenPerAccount: cfg.MaxOpenRunsPerAccount}
	a.billing = &billing.Billing{
		Store: s, Box: box, Log: log, Enabled: cfg.BillingEnabled, ParentOrg: cfg.HCBParentOrgID,
		HCB: &hcb.Client{Base: cfg.HCBBaseURL, ClientID: cfg.HCBClientID, ClientSecret: cfg.HCBClientSecret,
			RedirectURL: cfg.PublicURL + "/oauth/hcb/callback", HTTP: &http.Client{Timeout: 30 * time.Second}},
		MinCents: cfg.BillingMinCents, Interval: cfg.BillingInterval, Window: cfg.ReconcileWindow, Grace: a.grace,
	}
	networks := &network.Finder{Header: cfg.ClientIPHeader, Proxies: cfg.TrustedProxies, Log: log}
	a.tokens = &tokens.Service{Store: s, Billing: a.billing, Log: log, Enabled: cfg.TokenRequestsEnabled,
		SpendLimitMicros: cfg.DefaultSpendLimitMicros, RunMaxMicros: cfg.DefaultRunMaxMicros, LeastRunMicros: a.runs.LeastReserve(),
		Networks: networks, MaxOpenPerNetwork: cfg.MaxOpenTokenRequestsPerNetwork}
	api := proxy.New(proxy.Options{
		Store: s, Client: client, Log: log, Runs: a.runs, CacheTTL: cfg.CacheDefaultTTL, MaxBodyBytes: cfg.MaxBodyBytes,
		SyncTimeout: cfg.SyncTimeout, AllowFullPermissionActors: cfg.AllowFullPermissionActors, ClientIPHeader: cfg.ClientIPHeader,
	})
	mux := http.NewServeMux()
	mux.Handle("/v2/", api)
	mux.Handle("/admin/", admin.New(admin.Options{
		Store: s, Client: client, Runs: a.runs, Billing: a.billing, Tokens: a.tokens, PublicURL: cfg.PublicURL, Log: log, Username: cfg.AdminUsername, Password: cfg.AdminPassword,
		DefaultSpendLimitMicros: cfg.DefaultSpendLimitMicros, DefaultRunMaxMicros: cfg.DefaultRunMaxMicros,
		Networks: networks, Key: cfg.EncryptionKey,
	}))
	mux.Handle("/approve/", approve.New(approve.Options{Tokens: a.tokens, PublicURL: cfg.PublicURL, Log: log}))
	mux.Handle("/mcp", mcp.New(mcp.Options{
		Store: s, Tokens: a.tokens, Runs: a.runs, API: api, PublicURL: cfg.PublicURL, Origins: cfg.MCPAllowedOrigins, Log: log,
		Apify: &mcp.Upstream{Base: cfg.ApifyMCPURL, HTTP: &http.Client{Timeout: time.Minute}},
	}))
	mux.HandleFunc("GET /oauth/hcb/callback", a.callback)
	mux.HandleFunc("GET /health", a.health)
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "This is an Apify proxy. Use it as the base URL of an Apify client, or connect an agent to the MCP server at /mcp.")
	})
	a.handler = logx.Requests(log, proxy.Strict(mux))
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
// organization need not be an operator. The one-time state protects it, and a
// cookie too where only the browser that began may end it.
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
	s, err := a.billing.StateSession(r.Context(), q.Get("state"))
	if err != nil {
		a.log.Error("HCB sign-in failed", "err", err)
		page(http.StatusServiceUnavailable, "Not connected", "Something went wrong. Try again in a minute.")
		return
	}
	if s != nil {
		a.finishSession(w, r, s)
		return
	}
	if q.Get("code") == "" || q.Get("state") == "" {
		page(http.StatusBadRequest, "Not connected", "HCB did not approve the connection. Ask for a new link to try again.")
		return
	}
	gone := approve.LinkCookie(a.cfg.PublicURL, billing.LinkID(q.Get("state")), "")
	var secret string
	c, missing := r.Cookie(gone.Name)
	if missing == nil {
		secret = c.Value
	}
	names, err := a.billing.FinishLink(r.Context(), q.Get("state"), q.Get("code"), secret)
	if missing == nil && !errors.Is(err, billing.ErrBrowser) {
		http.SetCookie(w, gone) // used up, or the page says to ask for a new link
	}
	switch {
	case err == nil:
		page(http.StatusOK, "Connected", "Connected to "+strings.Join(names, ", ")+". You can close this page.")
	case errors.Is(err, billing.ErrBrowser):
		page(http.StatusForbidden, "Not connected", err.Error()+".")
	case errors.Is(err, billing.ErrBadState), errors.Is(err, billing.ErrWrongOrg), errors.Is(err, billing.ErrScopes), errors.Is(err, billing.ErrCannotPay):
		page(http.StatusBadRequest, "Not connected", err.Error()+".")
	default:
		a.log.Error("HCB connection failed", "err", err)
		page(http.StatusBadGateway, "Not connected", "HCB could not be reached. Ask for a new link and try again.")
	}
}

// finishSession ends a sign-in that began on the admin site or on the page of
// a token request, and sends the browser back there.
func (a *App) finishSession(w http.ResponseWriter, r *http.Request, s *billing.Session) {
	q := r.URL.Query()
	outcome := "connected"
	if q.Get("code") == "" {
		outcome = "denied"
	} else {
		// Only the browser that began has the cookie.
		var secret string
		if c, err := r.Cookie(approve.CookieName(a.cfg.PublicURL, s.RequestID)); err == nil {
			secret = c.Value
		}
		fresh, _, err := a.billing.FinishSession(r.Context(), q.Get("state"), q.Get("code"), secret)
		switch {
		case err == nil:
			http.SetCookie(w, approve.Cookie(a.cfg.PublicURL, s.RequestID, fresh))
		case errors.Is(err, billing.ErrBadState):
			outcome = "expired"
		case errors.Is(err, billing.ErrScopes):
			outcome = "denied"
		default:
			a.log.Error("HCB sign-in failed", "err", err)
			outcome = "failed"
		}
	}
	back := "/admin/"
	if s.RequestID != "" {
		back = "/approve/" + s.RequestID
	}
	http.Redirect(w, r, back+"?hcb="+outcome, http.StatusSeeOther)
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
		"DELETE FROM storage_claims WHERE expires_at < now()",
	} {
		_, err := a.store.Pool.Exec(ctx, sql)
		errs = append(errs, err)
	}
	return errors.Join(append(errs, a.billing.CleanUp(ctx), a.tokens.CleanUp(ctx))...)
}
