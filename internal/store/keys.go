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
	CreatedAt       time.Time  `json:"created_at"`
	LastUsedAt      *time.Time `json:"last_used_at"`
	RevokedAt       *time.Time `json:"revoked_at"`
}

// Identity is the authenticated caller of a request.
type Identity struct {
	KeyID       string
	AccountID   string
	AccountName string
	Suspended   bool
	// CacheTTLSeconds is the key's override, or else the account's.
	CacheTTLSeconds *int64
	// RunMaxMicros is the account's own charge limit per run.
	RunMaxMicros *int64
}

const keyColumns = `id, account_id, name, key_hint, cache_ttl_seconds, created_at, last_used_at, revoked_at`

func scanKey(row pgx.Row) (*APIKey, error) {
	var k APIKey
	err := row.Scan(&k.ID, &k.AccountID, &k.Name, &k.Hint, &k.CacheTTLSeconds, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt)
	if err != nil {
		return nil, Translate(err)
	}
	return &k, nil
}

// CreateAPIKey issues a key and returns its plaintext, which is not stored.
func (s *Store) CreateAPIKey(ctx context.Context, accountID, name string, ttl *int64) (*APIKey, string, error) {
	plain, err := secret.NewAPIKey()
	if err != nil {
		return nil, "", err
	}
	k, err := scanKey(s.Pool.QueryRow(ctx, `
		INSERT INTO api_keys (account_id, name, key_hash, key_hint, cache_ttl_seconds)
		VALUES ($1, $2, $3, $4, $5) RETURNING `+keyColumns,
		accountID, name, secret.HashAPIKey(plain), secret.Hint(plain), ttl))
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
		SELECT k.id, a.id, a.name, a.status = 'suspended', coalesce(k.cache_ttl_seconds, a.cache_ttl_seconds), a.run_max_micros,
		       k.last_used_at IS NULL OR k.last_used_at < now() - interval '1 minute'
		FROM api_keys k JOIN accounts a ON a.id = k.account_id
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL`, secret.HashAPIKey(plain)).
		Scan(&id.KeyID, &id.AccountID, &id.AccountName, &id.Suspended, &id.CacheTTLSeconds, &id.RunMaxMicros, &stale)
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
