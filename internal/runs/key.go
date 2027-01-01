package runs

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
)

// Known is an SQL expression over the table runs: what a run is known to have
// cost. The rest of Spend is only held for it.
const Known = `CASE WHEN state = 'start_failed' THEN 0 ELSE greatest(observed_micros, cost_micros) END`

// keyLeft returns what is left of a key's own limit. It leaves out the run row
// in except, and reports false for a key without a limit. With live, a key that
// was revoked or has expired is an error. The caller holds the lock on the
// account when the answer decides about new spending.
func keyLeft(ctx context.Context, db store.DB, key, except string, live bool) (int64, bool, error) {
	if key == "" {
		return 0, false, nil
	}
	var limit *int64
	var ended bool
	err := db.QueryRow(ctx, "SELECT max_spend_micros, revoked_at IS NOT NULL OR coalesce(expires_at <= now(), false) FROM api_keys WHERE id = $1", key).Scan(&limit, &ended)
	if err != nil {
		return 0, false, store.Translate(err)
	}
	if live && ended {
		return 0, false, ErrKeyEnded
	}
	if limit == nil {
		return 0, false, nil
	}
	// A limit is for the whole life of the key, so no month here.
	var spent int64
	err = db.QueryRow(ctx, "SELECT coalesce(sum("+Spend+"), 0)::bigint FROM runs WHERE api_key_id = $1 AND id::text <> $2", key, except).Scan(&spent)
	return *limit - spent, true, err
}

// ownKey refuses when a key with a limit starts up a run of another key, whose
// limit would then pay.
func ownKey(ctx context.Context, tx pgx.Tx, caller, owner string) error {
	_, limited, err := keyLeft(ctx, tx, caller, "", true)
	if err == nil && limited && caller != owner {
		return ErrOtherKey
	}
	return err
}

// Statuses of a key.
const (
	KeyActive    = "active"
	KeyExhausted = "exhausted"
	KeyExpired   = "expired"
	KeyRevoked   = "revoked"
	KeySuspended = "suspended"
	// KeyMonthOver means that the key has money left but the account, which it
	// shares with others, has none until next month.
	KeyMonthOver = "monthly_limit_reached"
)

// KeyStatus describes a key to whoever holds it.
type KeyStatus struct {
	Name   string
	Status string
	// MaxMicros is nil for a key without its own limit.
	MaxMicros *int64
	// RunMaxMicros is the most that one run may cost, by the key's own limit
	// or the account's.
	RunMaxMicros int64
	// SpentMicros is the known cost. HeldMicros is what open runs may still
	// cost on top.
	SpentMicros, HeldMicros int64
	// BilledMicros is what the organization was billed so far. It stays within
	// MaxMicros even if the runs cost more, which UnbilledMicros tells.
	BilledMicros, UnbilledMicros int64
	// LeastMicros is what the smallest run reserves.
	LeastMicros int64
	// RunsFull means that the key or its account has as many open runs as it
	// may, so the next one has to wait.
	RunsFull bool
	// Month is shared with everything else that the account pays for.
	Month     Budget
	ExpiresAt *time.Time
	// Organization is the name of the HCB organization that pays, if known.
	Organization string
}

// LeftMicros is what the key's own limit leaves for new runs.
func (k *KeyStatus) LeftMicros() int64 {
	if k.MaxMicros == nil {
		return 0
	}
	return max(0, *k.MaxMicros-k.SpentMicros-k.HeldMicros)
}

// NextRunMicros is what a run may cost that starts now. It is zero when not even
// the smallest one can start.
func (k *KeyStatus) NextRunMicros() int64 {
	if k.Status != KeyActive || k.RunsFull {
		return 0
	}
	n := min(k.RunMaxMicros, k.Month.LeftMicros)
	if k.MaxMicros != nil {
		n = min(n, k.LeftMicros())
	}
	if n < k.LeastMicros {
		return 0
	}
	return n
}

// Key looks a key up by its plaintext, even one that no longer works.
func (s *Service) Key(ctx context.Context, plain string) (*KeyStatus, error) {
	k := KeyStatus{LeastMicros: s.LeastReserve()}
	var revoked, expired, suspended bool
	var total int64
	var id, payer string
	var runMax *int64
	err := s.Store.Pool.QueryRow(ctx, `SELECT k.id::text, a.id::text, k.name, k.max_spend_micros, k.run_max_micros, coalesce(a.run_max_micros, $2), k.expires_at,
			k.revoked_at IS NOT NULL, coalesce(k.expires_at <= now(), false), a.status = 'suspended',
			coalesce((SELECT o.name FROM hcb_connection_orgs o WHERE o.org_id = a.hcb_org_id OR o.slug = a.hcb_org_id LIMIT 1), ''),
			(SELECT coalesce(sum(`+Known+`), 0)::bigint FROM runs WHERE api_key_id = k.id),
			(SELECT coalesce(sum(`+Spend+`), 0)::bigint FROM runs WHERE api_key_id = k.id)
		FROM api_keys k JOIN accounts o ON o.id = k.account_id JOIN accounts a ON a.id = coalesce(o.pool_id, o.id) WHERE k.key_hash = $1`, secret.HashAPIKey(plain), s.RunMaxMicros).
		Scan(&id, &payer, &k.Name, &k.MaxMicros, &runMax, &k.RunMaxMicros, &k.ExpiresAt, &revoked, &expired, &suspended, &k.Organization, &k.SpentMicros, &total)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if runMax != nil {
		k.RunMaxMicros = min(k.RunMaxMicros, *runMax)
	}
	k.HeldMicros = max(0, total-k.SpentMicros)
	if err := s.Store.Pool.QueryRow(ctx, "SELECT "+Billed+", "+Unbilled, id).Scan(&k.BilledMicros, &k.UnbilledMicros); err != nil {
		return nil, err
	}
	month, err := MonthBudget(ctx, s.Store.Pool, payer)
	if err != nil {
		return nil, err
	}
	k.Month = *month
	err = s.roomForRun(ctx, s.Store.Pool, payer, id, "")
	k.RunsFull = errors.Is(err, ErrKeyRuns) || errors.Is(err, ErrAccountRuns)
	if err != nil && !k.RunsFull {
		return nil, err
	}
	switch {
	case revoked:
		k.Status = KeyRevoked
	case expired:
		k.Status = KeyExpired
	case k.MaxMicros != nil && k.LeftMicros() < k.LeastMicros:
		k.Status = KeyExhausted
	case suspended:
		k.Status = KeySuspended
	case k.Month.LeftMicros < k.LeastMicros:
		k.Status = KeyMonthOver
	default:
		k.Status = KeyActive
	}
	return &k, nil
}
