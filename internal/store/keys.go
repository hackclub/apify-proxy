package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/secret"
)

// APIKey describes a key without revealing it.
type APIKey struct {
	ID              string     `json:"id"`
	AccountID       string     `json:"account_id"`
	Name            string     `json:"name"`
	Hint            string     `json:"hint"`
	CacheTTLSeconds *int64     `json:"cache_ttl_seconds"`
	MaxSpendMicros  *int64     `json:"max_spend_micros"`
	RunMaxMicros    *int64     `json:"run_max_micros"`
	ExpiresAt       *time.Time `json:"expires_at"`
	CreatedAt       time.Time  `json:"created_at"`
	LastUsedAt      *time.Time `json:"last_used_at"`
	RevokedAt       *time.Time `json:"revoked_at"`
}

// Identity is the authenticated caller of a request.
type Identity struct {
	KeyID string
	// AccountID owns the caller's runs and data.
	AccountID string
	// PayerID is the account that has the budget and the bill. It is the same
	// one, except for a one-off token.
	PayerID     string
	AccountName string
	Suspended   bool
	// CacheTTLSeconds is the key's override, or else the account's.
	CacheTTLSeconds *int64
	// RunMaxMicros is the account's own charge limit per run.
	RunMaxMicros *int64
	// KeyRunMaxMicros is the key's charge limit per run.
	KeyRunMaxMicros *int64
}

const keyColumns = `id, account_id, name, key_hint, cache_ttl_seconds, max_spend_micros, run_max_micros, expires_at, created_at, last_used_at, revoked_at`

func scanKey(row pgx.Row) (*APIKey, error) {
	var k APIKey
	err := row.Scan(&k.ID, &k.AccountID, &k.Name, &k.Hint, &k.CacheTTLSeconds, &k.MaxSpendMicros, &k.RunMaxMicros, &k.ExpiresAt, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt)
	if err != nil {
		return nil, Translate(err)
	}
	return &k, nil
}

// NewKey holds the settings of a key to create.
type NewKey struct {
	AccountID, Name string
	CacheTTLSeconds *int64
	// MaxSpendMicros limits what all runs of the key may cost together.
	MaxSpendMicros *int64
	// RunMaxMicros limits what one run of the key may cost.
	RunMaxMicros *int64
	ExpiresAt    *time.Time
}

// CreateAPIKey issues a key without own limits and returns its plaintext,
// which is not stored.
func (s *Store) CreateAPIKey(ctx context.Context, accountID, name string, ttl *int64) (*APIKey, string, error) {
	return IssueKey(ctx, s.Pool, NewKey{AccountID: accountID, Name: name, CacheTTLSeconds: ttl})
}

// IssueKey creates a key and returns its plaintext, which is not stored. Keys of
// an account see each other's runs and data. But a one-off token is for one
// agent, so each gets an account of its own, whose costs count for the token
// account it was made in.
func IssueKey(ctx context.Context, db DB, n NewKey) (*APIKey, string, error) {
	plain, err := secret.NewAPIKey()
	if err != nil {
		return nil, "", err
	}
	k, err := scanKey(db.QueryRow(ctx, `
		WITH own AS (INSERT INTO accounts (name, pool_id, spend_limit_micros)
			SELECT 'token ' || gen_random_uuid(), id, 0 FROM accounts WHERE id = $1 AND token_org_id IS NOT NULL RETURNING id)
		INSERT INTO api_keys (account_id, name, key_hash, key_hint, cache_ttl_seconds, max_spend_micros, run_max_micros, expires_at)
		VALUES (coalesce((SELECT id FROM own), $1), $2, $3, $4, $5, $6, $7, $8) RETURNING `+keyColumns,
		n.AccountID, n.Name, secret.HashAPIKey(plain), secret.Hint(plain), n.CacheTTLSeconds, n.MaxSpendMicros, n.RunMaxMicros, n.ExpiresAt))
	if err != nil {
		return nil, "", err
	}
	return k, plain, nil
}

// APIKeys lists an account's keys, newest first.
func (s *Store) APIKeys(ctx context.Context, accountID string) ([]*APIKey, error) {
	rows, err := s.Pool.Query(ctx, "SELECT "+keyColumns+" FROM api_keys WHERE account_id = $1 ORDER BY created_at DESC", accountID)
	if err != nil {
		return nil, Translate(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*APIKey, error) { return scanKey(r) })
}

// RevokeAPIKey stops a key from working. Runs it started are still billed.
func (s *Store) RevokeAPIKey(ctx context.Context, id string) error {
	return s.updateOne(ctx, "UPDATE api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE id = $1", id)
}

// Authenticate finds the caller for a plaintext key.
func (s *Store) Authenticate(ctx context.Context, plain string) (*Identity, error) {
	var id Identity
	var stale bool
	err := s.Pool.QueryRow(ctx, `
		SELECT k.id, k.account_id, a.id, a.name, a.status = 'suspended', coalesce(k.cache_ttl_seconds, a.cache_ttl_seconds), a.run_max_micros, k.run_max_micros,
		       k.last_used_at IS NULL OR k.last_used_at < now() - interval '1 minute'
		FROM api_keys k JOIN accounts o ON o.id = k.account_id JOIN accounts a ON a.id = coalesce(o.pool_id, o.id)
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at > now())`, secret.HashAPIKey(plain)).
		Scan(&id.KeyID, &id.AccountID, &id.PayerID, &id.AccountName, &id.Suspended, &id.CacheTTLSeconds, &id.RunMaxMicros, &id.KeyRunMaxMicros, &stale)
	if err != nil {
		return nil, Translate(err)
	}
	if stale {
		if _, err := s.Pool.Exec(ctx, "UPDATE api_keys SET last_used_at = now() WHERE id = $1", id.KeyID); err != nil {
			return nil, err
		}
	}
	return &id, nil
}
