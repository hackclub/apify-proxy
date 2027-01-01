// Package tokens makes API keys with a spending limit. An operator makes them
// directly. An agent can only ask for one: a person who manages an HCB
// organization must approve the request.
//
// The agent knows the request's ID and the claim secret. Neither of them can
// approve anything or reveal the person's organizations. That takes a
// billing.Session, and one exists only after a person signed in with HCB in
// their own browser.
package tokens

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/network"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
)

const (
	// decideWithin is how long a request waits for a person.
	decideWithin = 30 * time.Minute
	// collectWithin is how long an approved token waits for its agent.
	collectWithin = 24 * time.Hour
	// keepFor is how long a closed request stays visible.
	keepFor = 7 * 24 * time.Hour
	// maxPending bounds the open requests of everybody together.
	maxPending = 1000

	maxName, maxReason = 80, 500
	maxHours           = 365 * 24
	maxMicros          = 10_000 * money.MicrosPerUSD

	// ClaimPrefix starts every claim secret.
	ClaimPrefix = "apxc_"
)

// Statuses of a request.
const (
	Pending  = "pending"
	Approved = "approved"
	Denied   = "denied"
	Claimed  = "claimed"
	Expired  = "expired"
)

// Errors of requests.
var (
	ErrOff  = errors.New("token requests are turned off on this server")
	ErrBusy = errors.New("there are too many open token requests; try again later")
	// ErrNetworkBusy means that others can still ask.
	ErrNetworkBusy = errors.New("your network has too many open token requests; decide one or try again later")
	ErrClosed      = errors.New("this request was decided before or has expired; make a new one")
)

// InputError explains what is wrong with what a person or an agent sent.
type InputError string

func (e InputError) Error() string { return string(e) }

// Service makes tokens.
type Service struct {
	Store   *store.Store
	Billing *billing.Billing
	Log     *slog.Logger
	// Enabled lets agents make requests.
	Enabled bool
	// SpendLimitMicros is the monthly limit of an organization's tokens
	// together, until an operator changes it.
	SpendLimitMicros int64
	// RunMaxMicros is the limit of one run, unless the account has its own.
	RunMaxMicros int64
	// LeastRunMicros is what the smallest run reserves. A token needs room for
	// one.
	LeastRunMicros int64
	// Networks tells who asks.
	Networks *network.Finder
	// MaxOpenPerNetwork bounds the open requests of one network, so that it
	// cannot take the places of all others. Zero means no limit.
	MaxOpenPerNetwork int64

	limiter limiter
}

// Ask is a wish for a token, from an agent or a person. Numbers may be JSON
// numbers or strings.
type Ask struct {
	Name   string      `json:"name"`
	Reason string      `json:"reason"`
	Max    json.Number `json:"max_limit_usd"`
	RunMax json.Number `json:"per_run_limit_usd"`
	Hours  json.Number `json:"expires_in_hours"`
}

// Terms are the checked limits of a token.
type Terms struct {
	Name, Reason string
	MaxMicros    int64
	RunMaxMicros *int64
	// TTL is zero for a token that does not expire.
	TTL time.Duration
}

func (a Ask) terms() (*Terms, error) {
	t := &Terms{Name: clean(a.Name, maxName), Reason: clean(a.Reason, maxReason)}
	if t.Name == "" {
		t.Name = "One-off token"
	}
	var err error
	if t.MaxMicros, err = money.ParseUSD(a.Max.String()); err != nil || t.MaxMicros < money.MicrosPerCent || t.MaxMicros > maxMicros {
		return nil, InputError("max_limit_usd must be a USD amount from 0.01 to 10000, such as 10")
	}
	if a.RunMax != "" {
		n, err := money.ParseUSD(a.RunMax.String())
		if err != nil || n == 0 || n > t.MaxMicros {
			return nil, InputError("per_run_limit_usd must be a positive USD amount that is not above max_limit_usd")
		}
		t.RunMaxMicros = &n
	}
	if a.Hours != "" {
		n, err := strconv.Atoi(a.Hours.String())
		if err != nil || n < 1 || n > maxHours {
			return nil, InputError(fmt.Sprintf("expires_in_hours must be a whole number from 1 to %d", maxHours))
		}
		t.TTL = time.Duration(n) * time.Hour
	}
	return t, nil
}

// clean makes text from strangers safe to show on one line: no control
// characters and none that reorder or hide text.
func clean(s string, limit int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit-1]) + "…"
	}
	return s
}

// Request is an agent's request.
type Request struct {
	ID, Status string
	Terms
	// OrgName and OrgSlug are set once a person has approved.
	OrgName, OrgSlug string
	CreatedAt        time.Time
	// ExpiresAt ends the time to decide, or to collect after an approval.
	ExpiresAt time.Time

	account string
	claim   []byte
}

const requestColumns = `id::text, CASE WHEN status IN ('pending', 'approved') AND expires_at <= now() THEN 'expired' ELSE status END,
	name, reason, max_spend_micros, run_max_micros, coalesce(ttl_seconds, 0), org_name, org_slug, created_at, expires_at, coalesce(account_id::text, ''), claim_hash`

func scanRequest(row pgx.Row) (*Request, error) {
	var r Request
	var ttl int64
	err := row.Scan(&r.ID, &r.Status, &r.Name, &r.Reason, &r.MaxMicros, &r.RunMaxMicros, &ttl, &r.OrgName, &r.OrgSlug, &r.CreatedAt, &r.ExpiresAt, &r.account, &r.claim)
	if err != nil {
		return nil, store.Translate(err)
	}
	r.TTL = time.Duration(ttl) * time.Second
	return &r, nil
}

func seconds(d time.Duration) *int64 {
	if d == 0 {
		return nil
	}
	n := int64(d / time.Second)
	return &n
}

// Request records a wish from a caller in a network, as Networks names it. The
// claim secret goes to the caller only and is not stored.
func (s *Service) Request(ctx context.Context, from string, a Ask) (r *Request, claim string, err error) {
	if !s.Enabled {
		return nil, "", ErrOff
	}
	if !s.Billing.Configured() {
		return nil, "", billing.ErrNotConfigured
	}
	t, err := a.terms()
	if err != nil {
		return nil, "", err
	}
	if !s.limiter.allow(from, time.Now()) {
		return nil, "", ErrBusy
	}
	if claim, err = secret.Random(32); err != nil {
		return nil, "", err
	}
	claim = ClaimPrefix + claim
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		// Anyone can ask, so the number of open requests must stay small.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('token requests', 0))"); err != nil {
			return err
		}
		var open, here int64
		if err := tx.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE network = $1) FROM token_requests WHERE status = 'pending' AND expires_at > now()", from).Scan(&open, &here); err != nil {
			return err
		}
		if s.MaxOpenPerNetwork > 0 && here >= s.MaxOpenPerNetwork {
			return ErrNetworkBusy
		}
		if open >= maxPending {
			return ErrBusy
		}
		r, err = scanRequest(tx.QueryRow(ctx, `INSERT INTO token_requests (claim_hash, name, reason, max_spend_micros, run_max_micros, ttl_seconds, network, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8)) RETURNING `+requestColumns,
			secret.HashAPIKey(claim), t.Name, t.Reason, t.MaxMicros, t.RunMaxMicros, seconds(t.TTL), from, decideWithin.Seconds()))
		return err
	})
	if err != nil || r == nil {
		return nil, "", err
	}
	return r, claim, nil
}

// Lookup returns a request to whoever knows its ID.
func (s *Service) Lookup(ctx context.Context, id string) (*Request, error) {
	return scanRequest(s.Store.Pool.QueryRow(ctx, "SELECT "+requestColumns+" FROM token_requests WHERE id::text = $1", id))
}

func lock(ctx context.Context, tx pgx.Tx, id string) (*Request, error) {
	return scanRequest(tx.QueryRow(ctx, "SELECT "+requestColumns+" FROM token_requests WHERE id::text = $1 FOR UPDATE", id))
}

// Approve lets a signed-in person allow a request. They choose the organization
// and the final limits. The approval uses the session up.
func (s *Service) Approve(ctx context.Context, by *billing.Session, id, orgID string, a Ask) (*Request, error) {
	if by == nil || !by.SignedIn() || by.RequestID != id {
		return nil, billing.ErrSignedOut
	}
	t, err := a.terms()
	if err != nil {
		return nil, err
	}
	// HCB decides whether this person may spend the organization's money.
	org, err := s.Billing.Payer(ctx, by, orgID)
	if err != nil {
		return nil, err
	}
	working := s.Billing.Working(ctx, org.ID)
	var out *Request
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		r, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.Status != Pending {
			return ErrClosed
		}
		name := clean(org.Name, maxName)
		account, err := store.TokenAccount(ctx, tx, org.ID, name, s.SpendLimitMicros)
		if err != nil {
			return err
		}
		if t.MaxMicros > account.SpendLimitMicros {
			return InputError(fmt.Sprintf("the tokens of this organization may spend at most $%s a month; choose a lower limit or ask the operator to raise it", money.USD(account.SpendLimitMicros)))
		}
		if err := s.fits(ctx, tx, account, t); err != nil {
			return err
		}
		if err := s.Billing.Connect(ctx, tx, by, org, working); err != nil {
			return err
		}
		out, err = scanRequest(tx.QueryRow(ctx, `UPDATE token_requests SET status = 'approved', name = $2, max_spend_micros = $3, run_max_micros = $4, ttl_seconds = $5,
			account_id = $6, org_name = $7, org_slug = $8, decided_at = now(), expires_at = now() + make_interval(secs => $9) WHERE id::text = $1 RETURNING `+requestColumns,
			id, t.Name, t.MaxMicros, t.RunMaxMicros, seconds(t.TTL), account.ID, name, clean(org.Slug, maxName), collectWithin.Seconds()))
		if err != nil {
			return err
		}
		return s.Billing.Spend(ctx, tx, by)
	})
	if err != nil || out == nil {
		return nil, err
	}
	s.Log.Info("a token request was approved", "request", id, "account", out.account)
	return out, nil
}

// fits checks the terms against the organization's account, which the caller has
// locked. A token may be allowed more than the month has left, since it can
// last longer. But one that could not start anything is no use.
func (s *Service) fits(ctx context.Context, tx pgx.Tx, a *store.Account, t *Terms) error {
	if a.Status != store.AccountActive {
		return InputError("the tokens of this organization are suspended; ask the operator")
	}
	limit := s.runLimit(a)
	if t.RunMaxMicros != nil && *t.RunMaxMicros > limit {
		return InputError(fmt.Sprintf("one run may cost at most $%s here; choose a lower limit per run", money.USD(limit)))
	}
	if t.RunMaxMicros != nil {
		limit = *t.RunMaxMicros
	}
	if min(limit, t.MaxMicros) < s.LeastRunMicros {
		return InputError(fmt.Sprintf("even the smallest run needs room for $%s; choose higher limits", money.USD(s.LeastRunMicros)))
	}
	month, err := runs.MonthBudget(ctx, tx, a.ID)
	if err != nil {
		return err
	}
	if month.LeftMicros < max(1, s.LeastRunMicros) {
		return InputError(fmt.Sprintf("the tokens of this organization have no room left in their shared monthly limit of $%s, so a new one could not start anything before %s (UTC); ask the operator to raise the limit",
			money.USD(month.LimitMicros), month.ResetsAt.UTC().Format(time.DateOnly)))
	}
	return nil
}

func (s *Service) runLimit(a *store.Account) int64 {
	if a.RunMaxMicros != nil {
		return *a.RunMaxMicros
	}
	return s.RunMaxMicros
}

// Deny closes a request. This needs no sign-in, since it gives nothing away.
func (s *Service) Deny(ctx context.Context, id string) (*Request, error) {
	var out *Request
	err := s.Store.InTx(ctx, func(tx pgx.Tx) error {
		r, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.Status != Pending {
			return ErrClosed
		}
		out, err = scanRequest(tx.QueryRow(ctx, "UPDATE token_requests SET status = 'denied', decided_at = now() WHERE id::text = $1 RETURNING "+requestColumns, id))
		return err
	})
	if err != nil || out == nil {
		return nil, err
	}
	return out, nil
}

// Claim tells the requester how the request stands. Right after the approval
// it also returns the token, once: the token is made here and not stored.
func (s *Service) Claim(ctx context.Context, id, claim string) (r *Request, token string, err error) {
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		if r, err = lock(ctx, tx, id); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(r.claim, secret.HashAPIKey(claim)) != 1 {
			return store.ErrNotFound
		}
		if r.Status != Approved {
			return nil
		}
		k, plain, err := store.IssueKey(ctx, tx, r.key(r.account))
		if err != nil {
			return err
		}
		token = plain
		if k.ExpiresAt != nil {
			r.ExpiresAt = *k.ExpiresAt
		} else {
			r.ExpiresAt = time.Time{}
		}
		r.Status = Claimed
		_, err = tx.Exec(ctx, "UPDATE token_requests SET status = 'claimed', api_key_id = $2 WHERE id::text = $1", id, k.ID)
		return err
	})
	if err != nil || r == nil {
		return nil, "", err
	}
	return r, token, nil
}

func (t *Terms) key(account string) store.NewKey {
	k := store.NewKey{AccountID: account, Name: t.Name, MaxSpendMicros: &t.MaxMicros, RunMaxMicros: t.RunMaxMicros}
	if t.TTL > 0 {
		end := time.Now().Add(t.TTL)
		k.ExpiresAt = &end
	}
	return k
}

// Created is a token that an operator made.
type Created struct {
	ID, Name, Plain string
	// Account is the one that all tokens of the organization share.
	Account string
	OrgName string
	// RaisedToMicros is the account's new monthly limit if the operator raised
	// it, or else zero.
	RaisedToMicros int64
}

// Create makes a token for an organization that the signed-in operator may pay
// from. All tokens of the organization share its monthly limit, so that only
// grows when the operator gives a new one in monthly.
func (s *Service) Create(ctx context.Context, by *billing.Session, orgID string, a Ask, monthly json.Number) (*Created, error) {
	t, err := a.terms()
	if err != nil {
		return nil, err
	}
	var raise int64
	if monthly != "" {
		if raise, err = money.ParseUSD(monthly.String()); err != nil || raise < t.MaxMicros {
			return nil, InputError("monthly_limit_usd must be a USD amount that is not below max_limit_usd")
		}
	}
	org, err := s.Billing.Payer(ctx, by, orgID)
	if err != nil {
		return nil, err
	}
	working := s.Billing.Working(ctx, org.ID)
	out := &Created{OrgName: org.Name}
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		account, err := store.TokenAccount(ctx, tx, org.ID, clean(org.Name, maxName), s.SpendLimitMicros)
		if err != nil {
			return err
		}
		if raise > 0 && raise < account.SpendLimitMicros {
			return InputError(fmt.Sprintf("the monthly limit is $%s already; lower it on the page of the account", money.USD(account.SpendLimitMicros)))
		}
		if raise > account.SpendLimitMicros {
			out.RaisedToMicros = raise
			if _, err := tx.Exec(ctx, "UPDATE accounts SET spend_limit_micros = $2, updated_at = now() WHERE id = $1", account.ID, raise); err != nil {
				return err
			}
		} else if t.MaxMicros > account.SpendLimitMicros {
			return InputError(fmt.Sprintf("all tokens of this organization together may spend at most $%s a month; choose a lower limit, or raise the monthly limit too", money.USD(account.SpendLimitMicros)))
		}
		if err := s.fits(ctx, tx, account, t); err != nil {
			return err
		}
		if err := s.Billing.Connect(ctx, tx, by, org, working); err != nil {
			return err
		}
		k, plain, err := store.IssueKey(ctx, tx, t.key(account.ID))
		if err != nil {
			return err
		}
		out.ID, out.Name, out.Plain, out.Account = k.ID, k.Name, plain, account.ID
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Key checks the limits of a new key of an existing account. Without Max the
// key has no limit of its own.
func (a Ask) Key(account string) (store.NewKey, error) {
	limited := a.Max != ""
	if !limited {
		a.Max = "10000"
	}
	t, err := a.terms()
	if err != nil {
		return store.NewKey{}, err
	}
	k := t.key(account)
	if !limited {
		k.MaxSpendMicros = nil
	}
	return k, nil
}

// CleanUp removes old requests. What was approved stays as a record, but not
// where it came from, which only matters while a request is open.
func (s *Service) CleanUp(ctx context.Context) error {
	_, err := s.Store.Pool.Exec(ctx, "DELETE FROM token_requests WHERE status <> 'claimed' AND expires_at < now() - make_interval(secs => $1)", keepFor.Seconds())
	_, more := s.Store.Pool.Exec(ctx, "UPDATE token_requests SET network = NULL WHERE network IS NOT NULL AND (status <> 'pending' OR expires_at <= now())")
	return errors.Join(err, more)
}

// Explain returns the sentence for an error that the person or agent can do
// something about, and false for any other.
func Explain(err error) (string, bool) {
	if e, ok := errors.AsType[InputError](err); ok {
		return string(e), true
	}
	if errors.Is(err, store.ErrNotFound) {
		return "there is no such token request", true
	}
	for _, e := range []error{ErrOff, ErrNetworkBusy, ErrBusy, ErrClosed, billing.ErrNotConfigured, billing.ErrSignedOut, billing.ErrBadCode, billing.ErrCannotPay} {
		if errors.Is(err, e) {
			return e.Error(), true
		}
	}
	if _, ok := errors.AsType[*hcb.Error](err); ok {
		return "HCB did not answer as expected; try again in a minute", true
	}
	return "", false
}

// Decision is what a person decides about a request.
type Decision struct {
	Ask
	Approve bool   `json:"approve"`
	OrgID   string `json:"hcb_org_id"`
}

// Decide carries out a decision. Only an approval needs the session.
func (s *Service) Decide(ctx context.Context, by *billing.Session, id string, d Decision) (*Request, error) {
	if !d.Approve {
		return s.Deny(ctx, id)
	}
	return s.Approve(ctx, by, id, d.OrgID, d.Ask)
}

// View describes a request to whoever knows its ID.
func (s *Service) View(r *Request) map[string]any {
	v := map[string]any{"request_id": r.ID, "status": r.Status, "name": r.Name, "reason": r.Reason, "max_limit_usd": money.USD(r.MaxMicros),
		"per_run_limit_usd": nil, "expires_in_hours": nil, "default_run_limit_usd": money.USD(s.RunMaxMicros), "organization": nil}
	if r.RunMaxMicros != nil {
		v["per_run_limit_usd"] = money.USD(*r.RunMaxMicros)
	}
	if r.TTL > 0 {
		v["expires_in_hours"] = int64(r.TTL / time.Hour)
	}
	if !r.ExpiresAt.IsZero() {
		v["expires_at"] = r.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if r.OrgName != "" {
		v["organization"] = map[string]any{"name": r.OrgName, "slug": r.OrgSlug}
	}
	return v
}

// Organizations describes the choices of a signed-in person, with the monthly
// budget that the tokens of each organization share.
func (s *Service) Organizations(ctx context.Context, by *billing.Session) ([]map[string]any, error) {
	all, err := s.Billing.Organizations(ctx, by)
	if err != nil {
		return nil, err
	}
	resets, err := runs.NextMonth(ctx, s.Store.Pool)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, m := range all {
		v := map[string]any{"id": m.ID, "name": clean(m.Name, maxName), "slug": clean(m.Slug, maxName), "problem": m.Problem, "balance_cents": m.BalanceCents, "budget": nil}
		if m.Problem == "" {
			if v["budget"], err = s.budget(ctx, m.ID, resets); err != nil {
				return nil, err
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// budget describes what the tokens of an organization can spend now.
func (s *Service) budget(ctx context.Context, org string, resets time.Time) (map[string]any, error) {
	// This is what an organization starts with.
	month, run, suspended := &runs.Budget{LimitMicros: s.SpendLimitMicros, LeftMicros: s.SpendLimitMicros, ResetsAt: resets}, s.RunMaxMicros, false
	a, err := s.Store.TokenAccount(ctx, org)
	if err == nil {
		run, suspended = s.runLimit(a), a.Status != store.AccountActive
		month, err = runs.MonthBudget(ctx, s.Store.Pool, a.ID)
		if month == nil {
			return nil, err
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	v := Month(month)
	v["run_limit_usd"], v["suspended"] = money.USD(run), suspended
	return v, nil
}

// Month describes a monthly budget.
func Month(b *runs.Budget) map[string]any {
	return map[string]any{"monthly_limit_usd": money.USD(b.LimitMicros), "monthly_available_usd": money.USD(b.LeftMicros), "monthly_resets_at": b.ResetsAt.UTC().Format(time.RFC3339)}
}
