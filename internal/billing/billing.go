// Package billing charges accounts for their usage: it moves whole cents from
// each account's HCB organization to the parent organization.
//
// HCB has no idempotency key. So a transfer is recorded before it is sent, a
// lost answer makes it "unknown", and an unknown transfer is only sent again
// after HCB's own ledger shows that it did not happen.
package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/grace"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
)

// Transfer states.
const (
	StatePending   = "pending"
	StateCompleted = "completed"
	StateFailed    = "failed"
	StateUnknown   = "unknown"
)

const (
	maxAttempts  = 5
	firstBackoff = 15 * time.Minute
	// SuspendedForPayment is the suspension that a payment lifts.
	SuspendedForPayment = "payment_failed"
)

var (
	// ErrDisabled means that the service may not move money.
	ErrDisabled = errors.New("billing is turned off")
	// ErrNotAllowed refuses an action in the transfer's current state.
	ErrNotAllowed = errors.New("the transfer is not in a state that allows this")
)

// Billing charges accounts.
type Billing struct {
	Store     *store.Store
	HCB       *hcb.Client
	Box       *secret.Box
	Log       *slog.Logger
	Enabled   bool
	ParentOrg string
	// MinCents is the smallest transfer. Less stays on the balance.
	MinCents int64
	// Interval is the time between two automatic transfers of an account.
	Interval time.Duration
	// Window is how long a lost transfer may take to appear in the ledger.
	Window time.Duration
	// Grace holds the work that goes on after a caller left.
	Grace *grace.Group
}

// Balance is what an account owes, in micro-USD. It is negative for a credit.
func Balance(ctx context.Context, db store.DB, account string) (int64, error) {
	var n int64
	err := db.QueryRow(ctx, "SELECT coalesce(sum(amount_micros), 0)::bigint FROM ledger_entries WHERE account_id = $1", account).Scan(&n)
	return n, err
}

// Result counts what a sweep did.
type Result struct {
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	Unknown   int `json:"unknown"`
	Unlinked  int `json:"unlinked"`
}

// Sweep sends every transfer that is due. A manual sweep does not wait for the
// billing interval. Backoffs and open questions always count.
func (b *Billing) Sweep(ctx context.Context, manual bool) (Result, error) {
	var r Result
	if !b.Enabled {
		return r, ErrDisabled
	}
	if err := b.refreshServiceOrgs(ctx); err != nil {
		b.Log.Warn("organizations of the service user could not be read", "err", err)
	}
	rows, err := b.Store.Pool.Query(ctx, `SELECT id FROM accounts a WHERE hcb_org_id IS NOT NULL
		AND (SELECT coalesce(sum(amount_micros), 0) FROM ledger_entries WHERE account_id = a.id) >= $1 ORDER BY name`, money.MicrosPerCent)
	if err != nil {
		return r, err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return r, err
	}
	var errs []error
	for _, id := range accounts {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		state, err := b.charge(ctx, id, manual)
		if errors.Is(err, errReconnect) {
			r.Unlinked++
			continue
		}
		if err != nil {
			// One broken account must not stop the others.
			errs = append(errs, fmt.Errorf("account %s: %w", id, err))
			continue
		}
		switch state {
		case StateCompleted:
			r.Completed++
		case StateFailed:
			r.Failed++
		case StateUnknown:
			r.Unknown++
		case stateUnlinked:
			r.Unlinked++
		}
	}
	return r, errors.Join(errs...)
}

const stateUnlinked = "unlinked"

// transfer is a claimed transfer that is ready to send.
type transfer struct {
	payment
	id, account string
	attempts    int
}

// charge sends the next transfer of one account, if there is one. It returns
// the new state, or "" when nothing was due.
func (b *Billing) charge(ctx context.Context, account string, manual bool) (string, error) {
	a, err := b.Store.Account(ctx, account)
	if err != nil {
		return "", err
	}
	connection, org, err := b.connection(ctx, PurposeTransfer, a.HCBOrgID)
	if errors.Is(err, store.ErrNotFound) {
		return stateUnlinked, nil
	}
	if err != nil {
		return "", err
	}
	if org.Is(b.ParentOrg) {
		return stateUnlinked, nil // it would pay itself
	}
	// Check the connection first. A broken one is no failed transfer.
	if _, err := b.accessToken(ctx, connection, ""); err != nil {
		return "", err
	}
	t, err := b.claim(ctx, a, org.ID, manual)
	if err != nil || t == nil {
		return "", err
	}
	// From here the outcome must be recorded, even during a shutdown.
	caller := ctx
	ctx, cancel := b.Grace.Detach(ctx, 2*time.Minute)
	defer cancel()
	var sent *hcb.Transfer
	err = b.call(ctx, connection, func(access string) (err error) {
		if caller.Err() != nil || ctx.Err() != nil {
			return errStopped
		}
		sent, err = b.HCB.CreateTransfer(ctx, access, t.from, t.to, t.cents, "Apify usage "+t.token)
		return err
	})
	record, done := b.Grace.Record(ctx)
	defer done()
	return b.record(record, t, sent, err)
}

// errStopped means that the service stops, so nothing was sent.
var errStopped = errors.New("the service stopped before the transfer was sent")

// claim commits a pending transfer before anything is sent. It returns nil when
// nothing is due, or when the account has another organization by now.
func (b *Billing) claim(ctx context.Context, a *store.Account, from string, manual bool) (*transfer, error) {
	token, err := secret.Random(15)
	if err != nil {
		return nil, err
	}
	account := a.ID
	t := &transfer{account: account, payment: payment{from: from, to: b.ParentOrg, token: token}, attempts: 1}
	due := false
	err = b.Store.InTx(ctx, func(tx pgx.Tx) error {
		// The lock makes concurrent sweeps see each other's transfers.
		var payer string
		if err := tx.QueryRow(ctx, "SELECT coalesce(hcb_org_id, '') FROM accounts WHERE id = $1 FOR UPDATE", account).Scan(&payer); err != nil {
			return err
		}
		if payer != a.HCBOrgID {
			return nil
		}
		// Old usage that may be another organization's waits for an operator,
		// and so does the rest, since the balance is one sum.
		var unclear bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r JOIN ledger_entries l ON l.run_id = r.id WHERE r.account_id = $1 AND r.payer_org_id IS NULL)`, account).Scan(&unclear); err != nil {
			return err
		}
		if unclear {
			b.Log.Warn("an account does not pay until an operator says whose its old runs are", "account_id", account)
			return nil
		}
		balance, err := Balance(ctx, tx, account)
		if err != nil {
			return err
		}
		owed := money.WholeCents(balance)
		var retry bool
		err = tx.QueryRow(ctx, `SELECT id, amount_cents, attempts, token, state = 'failed' AND attention = '' AND next_attempt_at <= now() FROM hcb_transfers
			WHERE account_id = $1 AND (state IN ('pending', 'unknown') OR attention <> '' OR next_attempt_at IS NOT NULL)
			ORDER BY created_at LIMIT 1`, account).Scan(&t.id, &t.cents, &t.attempts, &t.token, &retry)
		if err == nil {
			if !retry {
				return nil
			}
			// A credit since then can make the old amount too large.
			if t.cents = min(t.cents, owed); t.cents == 0 {
				_, err := tx.Exec(ctx, "UPDATE hcb_transfers SET next_attempt_at = NULL, last_error = 'no longer owed' WHERE id = $1", t.id)
				return err
			}
			t.attempts++
			due = true
			_, err := tx.Exec(ctx, `UPDATE hcb_transfers SET state = 'pending', attempts = $2, amount_cents = $3, from_org_id = $4, to_org_id = $5,
				sent_at = now(), next_attempt_at = NULL WHERE id = $1`, t.id, t.attempts, t.cents, t.from, t.to)
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var recent bool
		err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hcb_transfers WHERE account_id = $1 AND created_at > now() - make_interval(secs => $2))",
			account, b.Interval.Seconds()).Scan(&recent)
		if err != nil || owed < b.MinCents || (recent && !manual) {
			return err
		}
		t.cents, due = owed, true
		return tx.QueryRow(ctx, `INSERT INTO hcb_transfers (account_id, from_org_id, to_org_id, amount_cents, token, state, sent_at)
			VALUES ($1, $2, $3, $4, $5, 'pending', now()) RETURNING id`, account, t.from, t.to, t.cents, t.token).Scan(&t.id)
	})
	if err != nil || !due {
		return nil, err
	}
	return t, nil
}

// record stores the outcome of a request that was sent.
func (b *Billing) record(ctx context.Context, t *transfer, sent *hcb.Transfer, err error) (string, error) {
	log := b.Log.With("transfer", t.id, "account_id", t.account, "cents", t.cents)
	wrong := ""
	if sent != nil {
		if err == nil {
			wrong = t.mismatch(sent)
		} else {
			wrong = t.conflict(sent)
		}
	}
	switch {
	case sent != nil && wrong != "":
		log.Error("HCB reports a different transfer than the one sent", "hcb_transfer", sent.ID, "difference", wrong)
		return StateUnknown, b.unknown(ctx, t.id, "HCB reports "+wrong+".", "HCB answered with "+wrong+". Check the parent's ledger.")
	case err == nil && sent != nil && sent.Dead():
		return StateFailed, b.fail(ctx, t, "HCB rejected the transfer.", "HCB rejected the transfer at once. Find out why, then retry it.")
	case err == nil && sent != nil:
		log.Info("transfer completed", "hcb_transfer", sent.ID)
		return StateCompleted, b.complete(ctx, t.id, sent)
	case errors.Is(err, errStopped):
		// HCB had no part in this, so it is no failed attempt.
		_, err := b.Store.Pool.Exec(ctx, `UPDATE hcb_transfers SET state = 'failed', attempts = greatest(attempts - 1, 0), next_attempt_at = now(), last_error = $2
			WHERE id = $1 AND state = 'pending'`, t.id, errStopped.Error())
		return StateFailed, err
	case errors.Is(err, errReconnect):
		return StateFailed, b.fail(ctx, t, err.Error(), "The HCB connection stopped working. Connect it again, then retry.")
	case !errors.Is(err, errNoToken) && !hcb.NotExecuted(err):
		log.Error("transfer outcome is unknown; it will not be sent again", "err", err)
		return StateUnknown, b.unknown(ctx, t.id, fmt.Sprint(err), "")
	}
	log.Warn("transfer refused", "attempt", t.attempts, "err", err)
	attention := ""
	if he, ok := errors.AsType[*hcb.Error](err); ok && (he.Status < 400 || he.Status == 401 || he.Status == 403 || he.Status == 404) {
		attention = "HCB does not allow this transfer. Check the connection and the organizations, then retry."
	} else if t.attempts >= maxAttempts {
		attention = fmt.Sprintf("HCB refused the transfer %d times.", t.attempts)
	}
	return StateFailed, b.fail(ctx, t, err.Error(), attention)
}

// fail records a transfer that did not happen. Without a reason for attention
// it is tried again later; with one the account is suspended.
func (b *Billing) fail(ctx context.Context, t *transfer, reason, attention string) error {
	var next *time.Time
	if attention == "" {
		at := time.Now().Add(firstBackoff << (t.attempts - 1))
		next = &at
	}
	return b.Store.InTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE hcb_transfers SET state = 'failed', next_attempt_at = $2, last_error = $3, attention = $4
			WHERE id = $1 AND state = 'pending'`, t.id, next, reason, attention)
		if err != nil || tag.RowsAffected() == 0 || attention == "" {
			return err
		}
		return suspend(ctx, tx, t.account)
	})
}

func suspend(ctx context.Context, tx pgx.Tx, account string) error {
	_, err := tx.Exec(ctx, "UPDATE accounts SET status = 'suspended', suspended_reason = $2, updated_at = now() WHERE id = $1 AND status = 'active'", account, SuspendedForPayment)
	return err
}

// unknown records that nobody knows whether a transfer happened. A mismatch is
// what HCB said that does not fit the payment; it holds the transfer like hold.
func (b *Billing) unknown(ctx context.Context, id, reason, mismatch string) error {
	_, err := b.Store.Pool.Exec(ctx, `UPDATE hcb_transfers SET state = 'unknown', last_error = $2, next_attempt_at = NULL,
			mismatch = coalesce(nullif($3, ''), mismatch), attention = coalesce(nullif($3, ''), mismatch)
		WHERE id = $1 AND state IN ('pending', 'unknown')`, id, reason, mismatch)
	return err
}

// complete credits a transfer that happened. Seeing it twice changes nothing.
func (b *Billing) complete(ctx context.Context, id string, sent *hcb.Transfer) error {
	return b.Store.InTx(ctx, func(tx pgx.Tx) error { return complete(ctx, tx, id, sent) })
}

func complete(ctx context.Context, tx pgx.Tx, id string, sent *hcb.Transfer) error {
	var account string
	var cents int64
	err := tx.QueryRow(ctx, `UPDATE hcb_transfers SET state = 'completed', completed_at = now(), attention = '', mismatch = '', last_error = '', next_attempt_at = NULL,
			hcb_transfer_id = nullif($2, ''), transaction_id = $3, remote_status = $4
		WHERE id = $1 AND state IN ('pending', 'unknown') RETURNING account_id, amount_cents`,
		id, sent.ID, sent.TransactionID, sent.Status).Scan(&account, &cents)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return store.Translate(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO ledger_entries (account_id, kind, amount_micros, transfer_id, reference) VALUES ($1, 'payment', $2, $3, $4)", account, -cents*money.MicrosPerCent, id, sent.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE accounts SET status = 'active', suspended_reason = '', updated_at = now() WHERE id = $1 AND status = 'suspended' AND suspended_reason = $2",
		account, SuspendedForPayment)
	return err
}

// Retry lets the next sweep send a failed transfer again.
func (b *Billing) Retry(ctx context.Context, id string) error {
	return b.decide(ctx, id, `UPDATE hcb_transfers SET attempts = 0, attention = '', next_attempt_at = now() WHERE id = $1 AND state = 'failed'
		AND (attention <> '' OR next_attempt_at IS NOT NULL)`)
}

// Cancel gives up on a failed transfer. The debt stays on the balance and the
// next sweep makes a new transfer for it.
func (b *Billing) Cancel(ctx context.Context, id string) error {
	return b.decide(ctx, id, `UPDATE hcb_transfers SET attention = '', next_attempt_at = NULL WHERE id = $1 AND state = 'failed'
		AND (attention <> '' OR next_attempt_at IS NOT NULL)`)
}

// Resolve records an operator's answer about an unknown transfer.
func (b *Billing) Resolve(ctx context.Context, id string, happened bool) error {
	if !happened {
		return b.decide(ctx, id, `UPDATE hcb_transfers SET state = 'failed', attempts = 0, attention = '', mismatch = '', next_attempt_at = now(),
			last_error = 'an operator confirmed that it did not happen' WHERE id = $1 AND state = 'unknown'`)
	}
	return b.Store.InTx(ctx, func(tx pgx.Tx) error {
		if err := oneRow(tx.Exec(ctx, "UPDATE hcb_transfers SET attention = '' WHERE id = $1 AND state = 'unknown'", id)); err != nil {
			return err
		}
		return complete(ctx, tx, id, &hcb.Transfer{Status: "completed"})
	})
}

func (b *Billing) decide(ctx context.Context, id, sql string) error {
	return oneRow(b.Store.Pool.Exec(ctx, sql, id))
}

func oneRow(tag interface{ RowsAffected() int64 }, err error) error {
	if err != nil {
		return store.Translate(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotAllowed
	}
	return nil
}
