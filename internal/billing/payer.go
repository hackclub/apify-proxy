package billing

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/money"
)

// An account owes its whole balance to one organization: the one that it has
// at the moment. So it may only get another one when everything from before is
// known and paid. Otherwise the new one would pay for what the old one used.
var (
	ErrOpenRuns      = errors.New("the current HCB organization still has to pay for runs whose cost is not final. Suspend the account, wait until all its runs have settled (about a day after the last one), and then change the organization")
	ErrOpenTransfers = errors.New("a transfer from the current HCB organization is not final yet. Wait for it or resolve it, and then change the organization")
	ErrUnpaid        = errors.New("the balance belongs to the current HCB organization. Collect it or write it off with a credit, and then change the organization")
)

// Leave checks that an account owes nothing to its current organization, and
// writes off what is left below a cent. The caller holds the account's lock,
// which keeps new runs and transfers out until the change is done.
func (b *Billing) Leave(ctx context.Context, tx pgx.Tx, account string) error {
	var runs, transfers bool
	// A run can start others until it ends, and those are only known once the
	// run list of Apify was read after that.
	err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM runs WHERE account_id IN (SELECT id FROM accounts WHERE id = $1 OR pool_id = $1) AND state <> 'start_failed' AND (
			state <> 'finished' OR check_at IS NOT NULL OR problem <> '' OR cost_micros IS NULL OR finished_at > (SELECT covered_until FROM reconcile_cursor))),
		EXISTS (SELECT 1 FROM hcb_transfers WHERE account_id = $1 AND (state IN ('pending', 'unknown') OR attention <> '' OR next_attempt_at IS NOT NULL
			OR (state = 'completed' AND remote_status NOT IN ('completed', ''))))`, account).Scan(&runs, &transfers)
	if err != nil {
		return err
	}
	if runs {
		return ErrOpenRuns
	}
	if transfers {
		return ErrOpenTransfers
	}
	balance, err := Balance(ctx, tx, account)
	if err != nil || balance == 0 {
		return err
	}
	if balance >= money.MicrosPerCent || balance <= -money.MicrosPerCent {
		return ErrUnpaid
	}
	kind := "credit"
	if balance < 0 {
		kind = "charge"
	}
	_, err = tx.Exec(ctx, "INSERT INTO ledger_entries (account_id, kind, amount_micros, note) VALUES ($1, $2, $3, 'less than a cent was left when the organization changed')", account, kind, -balance)
	return err
}
