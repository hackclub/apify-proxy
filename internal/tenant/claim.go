package tenant

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/store"
)

// NameOwner returns the account that a storage name is recorded for, or "".
func (t *Tenants) NameOwner(ctx context.Context, kind, name string) (string, error) {
	return one(t.Store.Pool.QueryRow(ctx, "SELECT account_id FROM resources WHERE kind = $1 AND name = $2", kind, name))
}

func one(row pgx.Row) (string, error) {
	var account string
	err := row.Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return account, err
}

// Claim is the right to create one storage name. Only one is live at a time.
type Claim struct {
	store                      *store.Store
	account, kind, name, token string
}

// ClaimName claims a name for at most d. When the name is claimed already it
// returns no claim and the account that has it, or "" if it ended just now.
func (t *Tenants) ClaimName(ctx context.Context, account, kind, name string, d time.Duration) (*Claim, string, error) {
	c := &Claim{t.Store, account, kind, name, rand.Text()}
	tag, err := t.Store.Pool.Exec(ctx, `INSERT INTO storage_claims AS s (kind, name, account_id, token, expires_at)
		VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))
		ON CONFLICT (kind, name) DO UPDATE SET account_id = excluded.account_id, token = excluded.token, lost = false, expires_at = excluded.expires_at
		WHERE s.expires_at < now() OR (s.lost AND s.account_id = excluded.account_id)`, kind, name, account, c.token, d.Seconds())
	if err != nil {
		return nil, "", err
	}
	if tag.RowsAffected() == 1 {
		return c, account, nil
	}
	holder, err := one(t.Store.Pool.QueryRow(ctx, "SELECT account_id FROM storage_claims WHERE kind = $1 AND name = $2", kind, name))
	return nil, holder, err
}

// Record records the created storage and ends the claim in one step, so that
// whoever claims the name next finds its owner. It fails with
// store.ErrConflict when the claim has ended.
func (c *Claim) Record(ctx context.Context, id string, snapshot any) error {
	return c.store.InTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM storage_claims WHERE token = $1 AND expires_at > now()", c.token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return store.ErrConflict
		}
		return AddStorage(ctx, tx, c.account, c.kind, id, c.name, nil, snapshot)
	})
}

// Release ends the claim. After a lost answer only the same account may claim
// the name again before the time is up.
func (c *Claim) Release(ctx context.Context, lost bool) error {
	sql := "DELETE FROM storage_claims WHERE token = $1"
	if lost {
		sql = "UPDATE storage_claims SET lost = true WHERE token = $1"
	}
	_, err := c.store.Pool.Exec(ctx, sql, c.token)
	return err
}
