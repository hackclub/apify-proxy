package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/store"
)

const (
	// pendingGrace is longer than any transfer request can take.
	pendingGrace = 10 * time.Minute
	// dateSlack covers time zones, since ledger lines only have a date.
	dateSlack = 48 * time.Hour
	maxPages  = 500
)

// open is a transfer with an unknown outcome.
type open struct {
	id, account, from, token string
	cents                    int64
	sent                     time.Time
}

// Reconcile looks unknown transfers up in the parent's ledger, and follows
// accepted transfers until HCB has reviewed them.
func (b *Billing) Reconcile(ctx context.Context) error {
	// The process stopped between recording and hearing the answer.
	_, err := b.Store.Pool.Exec(ctx, `UPDATE hcb_transfers SET state = 'unknown', last_error = 'the service stopped during the request'
		WHERE state = 'pending' AND sent_at < now() - make_interval(secs => $1)`, pendingGrace.Seconds())
	if err != nil {
		return err
	}
	if _, err := b.Store.Pool.Exec(ctx, "DELETE FROM oauth_states WHERE expires_at < now()"); err != nil {
		return err
	}
	return errors.Join(b.findLost(ctx), b.followReviews(ctx))
}

func (b *Billing) findLost(ctx context.Context) error {
	rows, err := b.Store.Pool.Query(ctx, "SELECT id, account_id, from_org_id, token, amount_cents, sent_at FROM hcb_transfers WHERE state = 'unknown'")
	if err != nil {
		return err
	}
	lost, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (o open, err error) {
		err = r.Scan(&o.id, &o.account, &o.from, &o.token, &o.cents, &o.sent)
		return o, err
	})
	if err != nil || len(lost) == 0 {
		return err
	}
	connection, org, err := b.connection(ctx, PurposeLedger, b.ParentOrg)
	if errors.Is(err, store.ErrNotFound) {
		for _, o := range lost {
			if time.Since(o.sent) > b.Window {
				if err := b.flag(ctx, o.id, "No connection can read the parent's ledger. Connect one, or check this transfer by hand."); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	since := lost[0].sent
	for _, o := range lost {
		if o.sent.Before(since) {
			since = o.sent
		}
	}
	seen, err := b.incoming(ctx, connection, org, since.Add(-dateSlack))
	if err != nil {
		for _, o := range lost {
			if time.Since(o.sent) > b.Window {
				err = errors.Join(err, b.flag(ctx, o.id, "The parent's ledger cannot be read. Check the ledger connection, or check this transfer by hand."))
			}
		}
		return fmt.Errorf("read the parent's ledger: %w", err)
	}
	var errs []error
	for _, o := range lost {
		errs = append(errs, b.judge(ctx, o, seen))
	}
	return errors.Join(errs...)
}

// incoming lists the transfers into the parent since a moment.
func (b *Billing) incoming(ctx context.Context, connection string, org hcb.Org, since time.Time) ([]*hcb.Transfer, error) {
	var out []*hcb.Transfer
	after := ""
	for range maxPages {
		var page []hcb.Transaction
		var more bool
		err := b.call(ctx, connection, func(access string) (err error) {
			page, more, err = b.HCB.Transactions(ctx, access, org.ID, after)
			return err
		})
		if err != nil {
			return nil, err
		}
		for i := range page {
			x := &page[i]
			if x.Transfer != nil && x.Transfer.To.Is(org.ID) && !x.Transfer.Dead() {
				out = append(out, x.Transfer)
			}
			// Pending lines come first whatever their age.
			if day, err := time.Parse(time.DateOnly, x.Date); err == nil && !x.Pending && day.Before(since) {
				return out, nil
			}
			after = x.ID
		}
		if !more {
			return out, nil
		}
		if len(page) == 0 {
			break
		}
	}
	return nil, errors.New("the ledger is incomplete")
}

// judge decides what happened to one lost transfer. Anything short of clear
// evidence goes to a person.
func (b *Billing) judge(ctx context.Context, o open, seen []*hcb.Transfer) error {
	var matches []*hcb.Transfer
	similar := false
	for _, x := range seen {
		if strings.Contains(x.Reason, o.token) {
			matches = append(matches, x)
			continue
		}
		if x.AmountCents == o.cents && x.From.Is(o.from) && !similar {
			var ours bool
			err := b.Store.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hcb_transfers WHERE hcb_transfer_id = $1 OR (id <> $2 AND strpos($3, token) > 0))",
				x.ID, o.id, x.Reason).Scan(&ours)
			if err != nil {
				return err
			}
			similar = !ours
		}
	}
	switch {
	case len(matches) > 1:
		return b.flag(ctx, o.id, fmt.Sprintf("The parent's ledger has %d transfers with this token.", len(matches)))
	case len(matches) == 1 && (matches[0].AmountCents != o.cents || !matches[0].From.Is(o.from)):
		return b.flag(ctx, o.id, "The parent's ledger has this token with another amount or sender.")
	case len(matches) == 1:
		b.Log.Info("found a lost transfer", "transfer", o.id, "hcb_transfer", matches[0].ID)
		return b.complete(ctx, o.id, matches[0])
	case similar:
		return b.flag(ctx, o.id, "The parent's ledger has a transfer of the same amount without this token. Check whether it is the same one.")
	case time.Since(o.sent) < b.Window:
		return nil
	}
	b.Log.Warn("a lost transfer never happened; it can be sent again", "transfer", o.id)
	_, err := b.Store.Pool.Exec(ctx, `UPDATE hcb_transfers SET state = 'failed', next_attempt_at = now(), attention = '', last_error = 'not in the parent''s ledger'
		WHERE id = $1 AND state = 'unknown' AND sent_at = $2`, o.id, o.sent)
	return err
}

func (b *Billing) flag(ctx context.Context, id, attention string) error {
	_, err := b.Store.Pool.Exec(ctx, "UPDATE hcb_transfers SET attention = $2 WHERE id = $1 AND state = 'unknown'", id, attention)
	return err
}

// followReviews takes a payment back when HCB rejects a transfer that it had
// accepted.
func (b *Billing) followReviews(ctx context.Context) error {
	rows, err := b.Store.Pool.Query(ctx, `SELECT id, transaction_id FROM hcb_transfers
		WHERE state = 'completed' AND remote_status NOT IN ('completed', '') AND transaction_id <> '' ORDER BY created_at`)
	if err != nil {
		return err
	}
	type review struct{ id, transaction string }
	waiting, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (v review, err error) {
		err = r.Scan(&v.id, &v.transaction)
		return v, err
	})
	if err != nil || len(waiting) == 0 {
		return err
	}
	connection, _, err := b.connection(ctx, PurposeLedger, b.ParentOrg)
	if errors.Is(err, store.ErrNotFound) {
		b.Log.Warn("transfers under review cannot be followed without a ledger connection", "count", len(waiting))
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range waiting {
		var x *hcb.Transaction
		err := b.call(ctx, connection, func(access string) (err error) {
			x, err = b.HCB.Transaction(ctx, access, v.transaction)
			return err
		})
		if err != nil || x == nil || x.Transfer == nil {
			errs = append(errs, fmt.Errorf("transfer %s: %w", v.id, errors.Join(err, errors.New("its review could not be read"))))
			continue
		}
		if x.Transfer.Dead() {
			errs = append(errs, b.reverse(ctx, v.id, x.Transfer.Status))
			continue
		}
		_, err = b.Store.Pool.Exec(ctx, "UPDATE hcb_transfers SET remote_status = $2 WHERE id = $1", v.id, x.Transfer.Status)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (b *Billing) reverse(ctx context.Context, id, status string) error {
	b.Log.Error("HCB rejected a transfer after review", "transfer", id, "status", status)
	return b.Store.InTx(ctx, func(tx pgx.Tx) error {
		var account string
		var cents int64
		var reference string
		if err := tx.QueryRow(ctx, "SELECT coalesce(hcb_transfer_id, '') FROM hcb_transfers WHERE id = $1 FOR UPDATE", id).Scan(&reference); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `UPDATE hcb_transfers SET state = 'failed', remote_status = $2, hcb_transfer_id = NULL, completed_at = NULL,
				last_error = 'rejected after review', attention = 'HCB rejected the transfer after a review. Find out why, then retry it.'
			WHERE id = $1 AND state = 'completed' RETURNING account_id, amount_cents`, id, status).Scan(&account, &cents)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO ledger_entries (account_id, kind, amount_micros, transfer_id, reference) VALUES ($1, 'payment_reversal', $2, $3, $4)",
			account, cents*money.MicrosPerCent, id, reference)
		if err != nil {
			return err
		}
		return suspend(ctx, tx, account)
	})
}
