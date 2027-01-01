// Package admin is the operator's side of the service: a JSON API and a small
// web page on top of it.
package admin

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/approve"
	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/network"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

//go:embed static
var static embed.FS

// Options configures the admin handler.
type Options struct {
	Store                   *store.Store
	Client                  *apify.Client
	Runs                    *runs.Service
	Billing                 *billing.Billing
	Tokens                  *tokens.Service
	PublicURL               string
	Log                     *slog.Logger
	Username, Password      string
	DefaultSpendLimitMicros int64
	DefaultRunMaxMicros     int64
	// Networks tells who sends a password.
	Networks *network.Finder
	// Key signs the cookies of known browsers.
	Key []byte
}

type server struct {
	Options
	guard guard
}

// withCookie is an answer that also sets a cookie.
type withCookie struct {
	body   any
	cookie *http.Cookie
}

// object is a JSON object.
type object = map[string]any

// problem is an error with a ready answer.
type problem struct {
	status  int
	message string
}

func (p *problem) Error() string { return p.message }

func bad(message string) error { return &problem{http.StatusBadRequest, message} }

// New returns the handler for everything below /admin/.
func New(o Options) http.Handler {
	s := &server{Options: o}
	mux := http.NewServeMux()
	route := func(pattern string, status int, f func(*http.Request) (any, error)) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /admin/api"+path, func(w http.ResponseWriter, r *http.Request) { s.answer(w, r, status, f) })
	}
	route("GET /overview", 200, s.overview)
	route("GET /accounts", 200, s.accounts)
	route("POST /accounts", 201, s.createAccount)
	route("GET /accounts/{id}", 200, s.account)
	route("PUT /accounts/{id}", 200, s.updateAccount)
	route("POST /accounts/{id}/suspend", 200, func(r *http.Request) (any, error) {
		return object{}, s.Store.SuspendAccount(r.Context(), r.PathValue("id"), "manual")
	})
	route("POST /accounts/{id}/resume", 200, func(r *http.Request) (any, error) {
		return object{}, s.Store.ResumeAccount(r.Context(), r.PathValue("id"))
	})
	route("GET /accounts/{id}/keys", 200, s.keys)
	route("POST /accounts/{id}/keys", 201, s.createKey)
	route("DELETE /keys/{id}", 200, func(r *http.Request) (any, error) {
		return object{}, s.Store.RevokeAPIKey(r.Context(), r.PathValue("id"))
	})
	route("GET /accounts/{id}/ledger", 200, s.ledger)
	route("POST /accounts/{id}/ledger", 201, s.addEntry)
	route("GET /accounts/{id}/runs", 200, s.accountRuns)
	route("GET /accounts/{id}/grants", 200, s.grants)
	route("POST /accounts/{id}/grants", 201, s.addGrant)
	route("DELETE /accounts/{id}/grants/{kind}/{resource}", 200, func(r *http.Request) (any, error) {
		t := &tenant.Tenants{Store: s.Store}
		return object{}, t.Revoke(r.Context(), r.PathValue("id"), r.PathValue("kind"), r.PathValue("resource"))
	})
	route("POST /accounts/{id}/link", 200, func(r *http.Request) (any, error) {
		return s.link(r, billing.PurposeTransfer, r.PathValue("id"))
	})
	route("GET /hcb", 200, s.hcbStatus)
	route("POST /hcb/sign-in", 200, s.hcbSignIn)
	route("DELETE /hcb/session", 200, s.hcbSignOut)
	route("GET /hcb/organizations", 200, s.hcbOrganizations)
	route("POST /hcb/organizations", 200, s.hcbConnect)
	route("GET /tokens", 200, s.listTokens)
	route("POST /tokens", 201, s.createToken)
	route("GET /connections", 200, s.connections)
	route("POST /connections/link", 200, func(r *http.Request) (any, error) {
		var in struct {
			Purpose billing.Purpose `json:"purpose"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Purpose != billing.PurposeLedger && in.Purpose != billing.PurposeService {
			return nil, bad("purpose must be ledger or service")
		}
		return s.link(r, in.Purpose, "")
	})
	route("DELETE /connections/{id}", 200, func(r *http.Request) (any, error) {
		return object{}, s.Billing.Disconnect(r.Context(), r.PathValue("id"))
	})
	route("GET /unattributed", 200, s.unattributed)
	route("POST /unattributed/{id}/assign", 200, func(r *http.Request) (any, error) {
		var in struct {
			Account string `json:"account_id"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return object{}, s.Runs.Assign(r.Context(), r.PathValue("id"), in.Account)
	})
	route("POST /unattributed/{id}/dismiss", 200, func(r *http.Request) (any, error) {
		return object{}, s.Runs.Dismiss(r.Context(), r.PathValue("id"))
	})
	route("GET /problem-runs", 200, s.problemRuns)
	route("POST /problem-runs/{id}/resolve", 200, func(r *http.Request) (any, error) {
		var in struct {
			Cost *string `json:"cost_usd"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Cost == nil {
			return nil, bad("cost_usd is required")
		}
		cost, err := money.ParseUSD(*in.Cost)
		if err != nil {
			return nil, bad("cost_usd must be a USD amount such as 0.25")
		}
		return object{}, s.Runs.ResolveCost(r.Context(), r.PathValue("id"), cost)
	})
	route("GET /held-runs", 200, func(r *http.Request) (any, error) { return s.list(r, runs.HeldRuns) })
	route("POST /accounts/{id}/old-runs", 200, func(r *http.Request) (any, error) {
		var in struct {
			Same *bool `json:"same_organization"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Same == nil {
			return nil, bad("same_organization is required")
		}
		return object{}, s.Runs.ResolvePayer(r.Context(), r.PathValue("id"), *in.Same)
	})
	route("GET /transfers", 200, s.transfers)
	route("POST /transfers/{id}/retry", 200, func(r *http.Request) (any, error) {
		return object{}, s.Billing.Retry(r.Context(), r.PathValue("id"))
	})
	route("POST /transfers/{id}/cancel", 200, func(r *http.Request) (any, error) {
		return object{}, s.Billing.Cancel(r.Context(), r.PathValue("id"))
	})
	route("POST /transfers/{id}/resolve", 200, func(r *http.Request) (any, error) {
		var in struct {
			Happened *bool `json:"happened"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Happened == nil {
			return nil, bad("happened is required")
		}
		return object{}, s.Billing.Resolve(r.Context(), r.PathValue("id"), *in.Happened)
	})
	route("POST /sweep", 200, func(r *http.Request) (any, error) { return s.Billing.Sweep(r.Context(), true) })
	route("POST /reconcile", 200, func(r *http.Request) (any, error) {
		err := errors.Join(s.Runs.Reconcile(r.Context()), s.Billing.Reconcile(r.Context()))
		if err != nil {
			s.Log.Error("manual reconciliation failed", "err", err)
			return nil, &problem{http.StatusBadGateway, "The reconciliation is incomplete. See the logs."}
		}
		return object{}, nil
	})
	mux.HandleFunc("/admin/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, object{"error": "no such endpoint"})
	})
	files, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	mux.Handle("/admin/", http.StripPrefix("/admin/", http.FileServerFS(files)))
	return s.protect(http.NewCrossOriginProtection().Handler(mux))
}

// protect requires the operator's password, slows down guesses and sets strict
// headers.
func (s *server) protect(next http.Handler) http.Handler {
	wantUser, wantPass := sha256.Sum256([]byte(s.Username)), sha256.Sum256([]byte(s.Password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		user, pass, ok := r.BasicAuth()
		gotUser, gotPass := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
		// Hashes have one length, so the comparison reveals nothing.
		match := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) & subtle.ConstantTimeCompare(gotPass[:], wantPass[:])
		// A request without a password is no guess. Browsers send one first.
		if ok && !s.admit(w, r, match == 1) {
			return
		}
		if !ok || match != 1 {
			h.Set("WWW-Authenticate", `Basic realm="admin", charset="UTF-8"`)
			writeJSON(w, http.StatusUnauthorized, object{"error": "wrong username or password"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) answer(w http.ResponseWriter, r *http.Request, status int, f func(*http.Request) (any, error)) {
	out, err := f(r)
	if err == nil {
		if c, ok := out.(withCookie); ok {
			http.SetCookie(w, c.cookie)
			out = c.body
		}
		writeJSON(w, status, out)
		return
	}
	status = http.StatusInternalServerError
	message := "Something went wrong. See the logs."
	if p, ok := errors.AsType[*problem](err); ok {
		status, message = p.status, p.message
	} else if words, ok := tokens.Explain(err); ok && !errors.Is(err, store.ErrNotFound) {
		if status, message = http.StatusBadRequest, words; errors.Is(err, billing.ErrSignedOut) || errors.Is(err, billing.ErrNotConfigured) {
			status = http.StatusConflict
		}
	} else if he, ok := errors.AsType[*hcb.Error](err); ok {
		status, message = http.StatusBadGateway, he.Error()
	} else {
		switch {
		case errors.Is(err, store.ErrNotFound), apify.IsStatus(err, http.StatusNotFound):
			status, message = http.StatusNotFound, "not found"
		case errors.Is(err, store.ErrConflict):
			status, message = http.StatusConflict, "already exists"
		case errors.Is(err, billing.ErrDisabled), errors.Is(err, billing.ErrNotAllowed), errors.Is(err, billing.ErrNoOrg),
			errors.Is(err, billing.ErrBound), errors.Is(err, billing.ErrUnclear), errors.Is(err, billing.ErrUnpaid):
			status, message = http.StatusConflict, err.Error()
		case errors.Is(err, runs.ErrPayer):
			status, message = http.StatusConflict, "An account without an organization cannot leave these runs to another one. Add another account instead."
		}
	}
	if status >= 500 {
		s.Log.Error("admin request failed", "route", logx.Route(r), "err", err)
	}
	writeJSON(w, status, object{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// decode reads exactly one JSON object and rejects unknown fields, so a typing
// error cannot silently leave a limit at its default.
func decode(r *http.Request, out any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return bad("the body could not be read")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return bad("the body is not the expected JSON object: " + err.Error())
	}
	if _, err := dec.Token(); err != io.EOF {
		return bad("the body has more than one JSON value")
	}
	return nil
}

func (s *server) link(r *http.Request, p billing.Purpose, account string) (any, error) {
	if s.Billing.HCB.ClientID == "" || s.Billing.HCB.ClientSecret == "" || s.Billing.ParentOrg == "" {
		return nil, &problem{http.StatusConflict, "Set HCB_CLIENT_ID, HCB_CLIENT_SECRET and HCB_PARENT_ORG_ID before linking HCB."}
	}
	l, err := s.Billing.StartLink(r.Context(), p, account)
	if err != nil {
		return nil, err
	}
	if l.Secret == "" {
		return object{"url": l.URL}, nil
	}
	return withCookie{object{"url": l.URL}, approve.LinkCookie(s.PublicURL, l.ID, l.Secret)}, nil
}

// list runs a query and returns its rows as objects. Columns that end in
// _micros become _usd strings.
func (s *server) list(r *http.Request, sql string, args ...any) (any, error) {
	rows, err := s.Store.Pool.Query(r.Context(), sql, args...)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToMap)
	if err != nil {
		return nil, store.Translate(err)
	}
	for _, m := range items {
		tidy(m)
	}
	return object{"items": append([]map[string]any{}, items...)}, nil
}

func tidy(m map[string]any) {
	for k, v := range m {
		if name, ok := strings.CutSuffix(k, "_micros"); ok {
			delete(m, k)
			if n, ok := v.(int64); ok {
				m[name+"_usd"] = money.USD(n)
			} else {
				m[name+"_usd"] = nil
			}
		}
		if t, ok := v.(time.Time); ok {
			m[k] = t.UTC().Format(time.RFC3339)
		}
	}
}
