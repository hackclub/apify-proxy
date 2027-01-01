package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Account statuses.
const (
	AccountActive    = "active"
	AccountSuspended = "suspended"
)

// Account is one billed child organization.
type Account struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	HCBOrgID         string    `json:"hcb_org_id"`
	Status           string    `json:"status"`
	SuspendedReason  string    `json:"suspended_reason"`
	SpendLimitMicros int64     `json:"spend_limit_micros"`
	RunMaxMicros     *int64    `json:"run_max_micros"`
	CacheTTLSeconds  *int64    `json:"cache_ttl_seconds"`
	CreatedAt        time.Time `json:"created_at"`
	// TokenOrgID is set on the account that holds the one-off tokens of an
	// HCB organization. Each of them also has an account of its own for its
	// runs and data, see IssueKey.
	TokenOrgID string `json:"token_org_id"`
}

// NewAccount holds the fields of an account to create.
type NewAccount struct {
	Name             string
	HCBOrgID         string
	SpendLimitMicros int64
	RunMaxMicros     *int64
	CacheTTLSeconds  *int64
}

const accountColumns = `id, name, coalesce(hcb_org_id, ''), status, suspended_reason,
	spend_limit_micros, run_max_micros, cache_ttl_seconds, created_at, coalesce(token_org_id, '')`

func scanAccount(row pgx.Row) (*Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.Name, &a.HCBOrgID, &a.Status, &a.SuspendedReason,
		&a.SpendLimitMicros, &a.RunMaxMicros, &a.CacheTTLSeconds, &a.CreatedAt, &a.TokenOrgID)
	if err != nil {
		return nil, Translate(err)
	}
	return &a, nil
}

// CreateAccount adds an active account.
func (s *Store) CreateAccount(ctx context.Context, n NewAccount) (*Account, error) {
	return InsertAccount(ctx, s.Pool, n)
}

// InsertAccount is CreateAccount inside a transaction.
func InsertAccount(ctx context.Context, db DB, n NewAccount) (*Account, error) {
	return scanAccount(db.QueryRow(ctx, `
		INSERT INTO accounts (name, hcb_org_id, spend_limit_micros, run_max_micros, cache_ttl_seconds)
		VALUES ($1, nullif($2, ''), $3, $4, $5) RETURNING `+accountColumns,
		n.Name, n.HCBOrgID, n.SpendLimitMicros, n.RunMaxMicros, n.CacheTTLSeconds))
}

// TokenAccount returns the account for the one-off tokens of an HCB
// organization, and creates it if needed. It stays locked until tx ends.
func TokenAccount(ctx context.Context, tx pgx.Tx, orgID, orgName string, spendLimit int64) (*Account, error) {
	// Names are unique. An operator may have taken the short one.
	for _, name := range []string{orgName + " (tokens)", orgName + " (tokens, " + orgID + ")"} {
		if _, err := tx.Exec(ctx, `INSERT INTO accounts (name, hcb_org_id, token_org_id, spend_limit_micros) VALUES ($1, $2, $2, $3)
			ON CONFLICT DO NOTHING`, name, orgID, spendLimit); err != nil {
			return nil, err
		}
		a, err := scanAccount(tx.QueryRow(ctx, "SELECT "+accountColumns+" FROM accounts WHERE token_org_id = $1 FOR NO KEY UPDATE", orgID))
		if !errors.Is(err, ErrNotFound) {
			return a, err
		}
	}
	return nil, ErrConflict
}

// TokenAccount returns the account for the one-off tokens of an HCB
// organization, if it has any yet.
func (s *Store) TokenAccount(ctx context.Context, orgID string) (*Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, "SELECT "+accountColumns+" FROM accounts WHERE token_org_id = $1", orgID))
}

// Account returns one account.
func (s *Store) Account(ctx context.Context, id string) (*Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, "SELECT "+accountColumns+" FROM accounts WHERE id = $1", id))
}

// Accounts returns every account by name, without those of single tokens.
func (s *Store) Accounts(ctx context.Context) ([]*Account, error) {
	rows, err := s.Pool.Query(ctx, "SELECT "+accountColumns+" FROM accounts WHERE pool_id IS NULL ORDER BY name")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Account, error) { return scanAccount(r) })
}

// UpdateAccount replaces the settings of an account.
func UpdateAccount(ctx context.Context, db DB, id string, n NewAccount) (*Account, error) {
	return scanAccount(db.QueryRow(ctx, `
		UPDATE accounts SET name = $2, hcb_org_id = nullif($3, ''), spend_limit_micros = $4, run_max_micros = $5, cache_ttl_seconds = $6, updated_at = now()
		WHERE id = $1 RETURNING `+accountColumns,
		id, n.Name, n.HCBOrgID, n.SpendLimitMicros, n.RunMaxMicros, n.CacheTTLSeconds))
}

// LockAccount returns one account and keeps others from billing it or starting
// runs for it until tx ends. Recording the cost of a run goes on, since that
// holds the run, which the caller may want next.
func LockAccount(ctx context.Context, tx pgx.Tx, id string) (*Account, error) {
	return scanAccount(tx.QueryRow(ctx, "SELECT "+accountColumns+" FROM accounts WHERE id = $1 AND pool_id IS NULL FOR NO KEY UPDATE", id))
}

// SuspendAccount blocks new runs for an account.
func (s *Store) SuspendAccount(ctx context.Context, id, reason string) error {
	return s.updateOne(ctx, `UPDATE accounts SET status = 'suspended', suspended_reason = $2, updated_at = now() WHERE id = $1`, id, reason)
}

// ResumeAccount lifts a suspension.
func (s *Store) ResumeAccount(ctx context.Context, id string) error {
	return s.updateOne(ctx, `UPDATE accounts SET status = 'active', suspended_reason = '', updated_at = now() WHERE id = $1`, id)
}

func (s *Store) updateOne(ctx context.Context, sql string, args ...any) error {
	tag, err := s.Pool.Exec(ctx, sql, args...)
	if err != nil {
		return Translate(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
