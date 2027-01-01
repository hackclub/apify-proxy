package runs

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/store"
)

// ErrPayer refuses to continue a run that the account's organization does not
// pay for.
var ErrPayer = errors.New("another organization may have to pay for this run")

// otherPayer marks runs that the account's organization never pays for.
const otherPayer = "-"

// currentPayer is an SQL expression over the table runs: the organization that
// the account of a run has now, or an empty string.
const currentPayer = `(SELECT coalesce(p.hcb_org_id, '') FROM accounts o JOIN accounts p ON p.id = coalesce(o.pool_id, o.id) WHERE o.id = runs.account_id)`

// billable is an SQL condition over the table runs: the account's organization
// is the one that the run belongs to. It is false when nobody knows.
const billable = `coalesce(payer_org_id = ` + currentPayer + `, false)`

// booked is an SQL expression over the table runs: what is in the ledger for a
// run, without what was above the limit of its key. It is the cost, unless the
// run is not billable. Then the difference is held back.
const booked = `(SELECT coalesce(sum(l.amount_micros), 0)::bigint FROM ledger_entries l WHERE l.run_id = runs.id AND l.kind IN ('usage', 'adjustment'))`

// Attribute says that the runs of a paying account which had one of these
// organizations belong to the one that it has now, and bills what was held back
// for them. With unclear, so do those whose organization nobody knows. The
// caller holds the lock on the account.
func (s *Service) Attribute(ctx context.Context, tx pgx.Tx, account string, unclear bool, from ...string) error {
	// Writing every row waits for costs that are being recorded right now.
	_, err := tx.Exec(ctx, `UPDATE runs SET payer_org_id = CASE WHEN payer_org_id = ANY ($2) OR (payer_org_id IS NULL AND $3) THEN `+currentPayer+` ELSE payer_org_id END
		WHERE `+family, account, append([]string{}, from...), unclear)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, "SELECT id::text, cost_micros FROM runs WHERE "+family+" AND cost_micros IS NOT NULL AND "+billable+" AND cost_micros <> "+booked, account)
	if err != nil {
		return err
	}
	type cost struct {
		ID     string
		Micros int64
	}
	held, err := pgx.CollectRows(rows, pgx.RowToStructByPos[cost])
	if err != nil {
		return err
	}
	for _, c := range held {
		if err := setCost(ctx, tx, c.ID, account, c.Micros); err != nil {
			return err
		}
	}
	return nil
}

// ResolvePayer is the operator's answer for the old runs whose organization
// nobody knows: either the account never had another one, or its organization
// does not pay for them.
func (s *Service) ResolvePayer(ctx context.Context, account string, same bool) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		a, err := store.LockAccount(ctx, tx, account)
		if err != nil {
			return err
		}
		if same {
			return s.Attribute(ctx, tx, a.ID, true)
		}
		if a.HCBOrgID == "" {
			// Nothing would keep the next organization from paying the balance.
			return ErrPayer
		}
		// What is on the bill already goes off it again, as far as it is unpaid.
		_, err = tx.Exec(ctx, `INSERT INTO ledger_entries (account_id, kind, amount_micros, note)
			SELECT $1, 'credit', -n, 'usage of an earlier organization' FROM (SELECT least(
				(SELECT coalesce(sum(amount_micros), 0) FROM ledger_entries WHERE account_id = $1),
				(SELECT coalesce(sum(`+booked+`), 0) FROM runs WHERE payer_org_id IS NULL AND `+family+`))::bigint AS n) x WHERE n > 0`, a.ID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE runs SET payer_org_id = $2 WHERE payer_org_id IS NULL AND "+family, a.ID, otherPayer)
		return err
	})
}

// HeldRuns is a query for the operator: the runs that wait for that answer, and
// those of other organizations with a correction that nobody was billed.
const HeldRuns = `SELECT a.id::text AS account_id, a.name AS account, coalesce(a.hcb_org_id, '') AS hcb_org_id, x.payer_org_id IS NULL AS unclear,
		coalesce(nullif(x.payer_org_id, '` + otherPayer + `'), '') AS payer_org_id, count(*) AS runs, sum(x.booked)::bigint AS booked_micros, sum(x.held)::bigint AS held_micros
	FROM (SELECT account_id, payer_org_id, ` + booked + ` AS booked, coalesce(cost_micros, 0) - ` + booked + ` AS held FROM runs WHERE NOT ` + billable + `) x
	JOIN accounts o ON o.id = x.account_id JOIN accounts a ON a.id = coalesce(o.pool_id, o.id)
	GROUP BY a.id, x.payer_org_id HAVING x.payer_org_id IS NULL OR sum(abs(x.held)) > 0 ORDER BY a.name, x.payer_org_id`
