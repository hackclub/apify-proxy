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
	payment
	id, account string
	sent        time.Time
}

// payment is what identifies a transfer at HCB.
type payment struct {
	from, to, token string
	cents           int64
}

// mismatch says how a transfer at HCB differs from the payment, or "".
func (p payment) mismatch(x *hcb.Transfer) string {
	switch {
	case x.AmountCents != p.cents:
		return "another amount"
	case !x.From.Is(p.from):
		return "another sender"
	case !x.To.Is(p.to):
		return "another recipient"
	case !strings.Contains(x.Reason, p.token):
		return "another name"
	case !x.Dead() && !x.Settled() && !x.InReview():
		return "a status that the proxy does not know"
	}
	return ""
}

// conflict is mismatch for an answer that is incomplete. Only what is there can
// contradict the payment; what is missing says nothing.
func (p payment) conflict(x *hcb.Transfer) string {
	there := func(o hcb.Org) bool { return o.ID != "" || o.Slug != "" }
	switch {
	case x.AmountCents != 0 && x.AmountCents != p.cents:
		return "another amount"
	case there(x.From) && !x.From.Is(p.from):
		return "another sender"
	case there(x.To) && !x.To.Is(p.to):
		return "another recipient"
	case x.Reason != "" && !strings.Contains(x.Reason, p.token):
		return "another name"
	case x.Status != "" && !x.Dead() && !x.Settled() && x.Status != "pending":
		return "a status that the proxy does not know"
	}
	return ""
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
	rows, err := b.Store.Pool.Query(ctx, "SELECT id, account_id, from_org_id, to_org_id, token, amount_cents, sent_at FROM hcb_transfers WHERE state = 'unknown'")
	if err != nil {
		return err
	}
	lost, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (o open, err error) {
		err = r.Scan(&o.id, &o.account, &o.from, &o.to, &o.token, &o.cents, &o.sent)
		return o, err
	})
	if err != nil {
		return err
	}
	// The parent can have changed since a transfer was sent. Only the ledger of
	// its own recipient shows what happened.
	groups := map[string][]open{}
	for _, o := range lost {
		groups[o.to] = append(groups[o.to], o)
	}
	var errs []error
	for to, group := range groups {
		errs = append(errs, b.findIn(ctx, to, group))
	}
	return errors.Join(errs...)
}

// findIn looks for transfers in the ledger of their recipient.
func (b *Billing) findIn(ctx context.Context, to string, lost []open) error {
	connection, org, err := b.connection(ctx, PurposeLedger, to)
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
	seen, err := b.transfers(ctx, connection, org, since.Add(-dateSlack))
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

var errLedger = errors.New("the ledger is incomplete")

// transfers lists the transfers in a ledger since a moment. It fails unless
// every line since then was read.
func (b *Billing) transfers(ctx context.Context, connection string, org hcb.Org, since time.Time) ([]*hcb.Transfer, error) {
	var out []*hcb.Transfer
	seen := map[string]bool{}
	after, newest, sorted, total := "", time.Time{}, true, 0
	for range maxPages {
		var page *hcb.Page
		err := b.call(ctx, connection, func(access string) (err error) {
			page, err = b.HCB.Transactions(ctx, access, org.ID, after)
			return err
		})
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errLedger
		}
		// New lines can join while the list is read. A smaller total means that
		// lines went away, and then the count below proves nothing.
		if page.Total < total {
			return nil, errLedger
		}
		total = page.Total
		old := false
		for i := range page.Rows {
			x := &page.Rows[i]
			if seen[x.ID] {
				return nil, errLedger
			}
			seen[x.ID], after = true, x.ID
			if t := x.Transfer; t != nil {
				if t.TransactionID == "" {
					t.TransactionID = x.ID
				}
				out = append(out, t)
			}
			// Settled lines follow the pending ones, newest first.
			day, err := time.Parse(time.DateOnly, x.Date)
			switch {
			case x.Pending:
				sorted = sorted && newest.IsZero()
			case err != nil:
				sorted = false
			default:
				sorted = sorted && (newest.IsZero() || !day.After(newest))
				newest = day
				old = old || day.Before(since)
			}
		}
		// The count tells a complete list from a cut one.
		if n := len(seen); n > page.Total || page.More != (n < page.Total) || (page.More && len(page.Rows) == 0) {
			return nil, errLedger
		}
		if !page.More || (old && sorted) {
			return out, nil
		}
	}
	return nil, errLedger
}

// judge decides what happened to one lost transfer. Anything short of clear
// evidence goes to a person.
func (b *Billing) judge(ctx context.Context, o open, seen []*hcb.Transfer) error {
	var matches []*hcb.Transfer
	similar := false
	for _, x := range seen {
		if strings.Contains(x.Reason, o.token) {
			// A rejected transfer moved no money.
			if !x.Dead() || o.mismatch(x) != "" {
				matches = append(matches, x)
			}
			continue
		}
		if x.AmountCents == o.cents && x.From.Is(o.from) && x.To.Is(o.to) && !x.Dead() && !similar {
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
		return b.hold(ctx, o.id, fmt.Sprintf("The parent's ledger has %d transfers with this token.", len(matches)))
	case len(matches) == 1 && o.mismatch(matches[0]) != "":
		return b.hold(ctx, o.id, "The parent's ledger has this token with "+o.mismatch(matches[0])+".")
	case len(matches) == 1:
		b.Log.Info("found a lost transfer", "transfer", o.id, "hcb_transfer", matches[0].ID)
		return b.complete(ctx, o.id, matches[0])
	case similar:
		return b.hold(ctx, o.id, "The parent's ledger has a transfer of the same amount without this token. Check whether it is the same one.")
	case time.Since(o.sent) < b.Window:
		return nil
	}
	// After a mismatch, money may have gone to a place that this ledger does not
	// show. Absence here proves nothing then, and the hold stays.
	tag, err := b.Store.Pool.Exec(ctx, `UPDATE hcb_transfers SET state = 'failed', next_attempt_at = now(), attention = '', last_error = 'not in the parent''s ledger'
		WHERE id = $1 AND state = 'unknown' AND sent_at = $2 AND mismatch = ''`, o.id, o.sent)
	if err == nil && tag.RowsAffected() > 0 {
		b.Log.Warn("a lost transfer never happened; it can be sent again", "transfer", o.id)
	}
	return err
}

// hold keeps an unknown transfer until a verified match or an operator settles
// it. Later lookups that find nothing do not end a hold.
func (b *Billing) hold(ctx context.Context, id, mismatch string) error {
	_, err := b.Store.Pool.Exec(ctx, "UPDATE hcb_transfers SET mismatch = $2, attention = $2 WHERE id = $1 AND state = 'unknown'", id, mismatch)
	return err
}

// flag asks for attention until the ledger can be read. The reason of a hold
// says more, so it stays.
func (b *Billing) flag(ctx context.Context, id, attention string) error {
	_, err := b.Store.Pool.Exec(ctx, "UPDATE hcb_transfers SET attention = $2 WHERE id = $1 AND state = 'unknown' AND mismatch = ''", id, attention)
	return err
}

// followReviews takes a payment back when HCB rejects a transfer that it had
// accepted.
func (b *Billing) followReviews(ctx context.Context) error {
	rows, err := b.Store.Pool.Query(ctx, `SELECT id, transaction_id, coalesce(hcb_transfer_id, ''), from_org_id, to_org_id, token, amount_cents FROM hcb_transfers
		WHERE state = 'completed' AND remote_status NOT IN ('completed', '') AND transaction_id <> '' ORDER BY created_at`)
	if err != nil {
		return err
	}
	type review struct {
		payment
		id, transaction, remote string
	}
	waiting, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (v review, err error) {
		err = r.Scan(&v.id, &v.transaction, &v.remote, &v.from, &v.to, &v.token, &v.cents)
		return v, err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range waiting {
		connection, _, err := b.connection(ctx, PurposeLedger, v.to)
		if errors.Is(err, store.ErrNotFound) {
			b.Log.Warn("a transfer under review cannot be followed without a ledger connection", "transfer", v.id)
			continue
		}
		if err != nil {
			return err
		}
		var x *hcb.Transaction
		err = b.call(ctx, connection, func(access string) (err error) {
			x, err = b.HCB.Transaction(ctx, access, v.transaction)
			return err
		})
		if err != nil || x == nil || x.Transfer == nil {
			errs = append(errs, fmt.Errorf("transfer %s: %w", v.id, errors.Join(err, errors.New("its review could not be read"))))
			continue
		}
		if x.Transfer.TransactionID == "" {
			x.Transfer.TransactionID = x.ID
		}
		if wrong := v.mismatch(x.Transfer); wrong != "" || x.Transfer.ID != v.remote {
			errs = append(errs, fmt.Errorf("transfer %s: its review describes another transfer (%s)", v.id, wrong))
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
