package billing

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/hcb"
)

// The ledger of an account belongs to one organization. What a run cost can
// still be corrected long after it was paid, in both directions: whenever
// somebody reads the run or starts it again. A transfer can also come back. So
// an account with runs or transfers keeps its organization for good.
var (
	ErrBound   = errors.New("this account has runs or transfers, and later corrections of them belong to the HCB organization that it had. Add another account for the new organization")
	ErrUnclear = errors.New("this account has runs from before the upgrade, and another HCB organization may have to pay for them. Say on the Attention page whether the account ever had another organization, or add another account")
	ErrUnpaid  = errors.New("the balance belongs to the current HCB organization. Balance it with a credit or a charge, and then change the organization")
)

// Leave checks that an account can give up its organization. The caller holds
// the account's lock, which keeps new runs and transfers out until the change
// is done. A start that failed counts too, because it stays possible that Apify
// shows its run later.
func (b *Billing) Leave(ctx context.Context, tx pgx.Tx, account string) error {
	var bound bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE account_id IN (SELECT id FROM accounts WHERE id = $1 OR pool_id = $1))
		OR EXISTS (SELECT 1 FROM hcb_transfers WHERE account_id = $1)`, account).Scan(&bound)
	if err != nil {
		return err
	}
	if bound {
		return ErrBound
	}
	balance, err := Balance(ctx, tx, account)
	if err == nil && balance != 0 {
		return ErrUnpaid
	}
	return err
}

// Join checks that an account without an organization can get this one. It then
// pays what the account owes from before. An account that had another
// organization can only go back to that one. The absence of a transfer proves
// nothing, so runs of which nobody knows that come first.
func (b *Billing) Join(ctx context.Context, tx pgx.Tx, account string, org *hcb.Org) error {
	var other, unclear bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hcb_transfers WHERE account_id = $1 AND from_org_id NOT IN ($2, $3))
			OR EXISTS (SELECT 1 FROM runs WHERE account_id = $1 AND payer_org_id NOT IN ('', $2, $3)),
		EXISTS (SELECT 1 FROM runs WHERE account_id = $1 AND payer_org_id IS NULL)`, account, org.ID, org.Slug).Scan(&other, &unclear)
	switch {
	case err != nil:
		return err
	case other:
		return ErrBound
	case unclear:
		return ErrUnclear
	}
	return nil
}
