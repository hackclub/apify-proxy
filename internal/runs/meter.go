package runs

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/store"
)

const (
	// lease is how long a worker owns a due run. A crash delays the next try
	// by this much.
	lease = 2 * time.Minute
	// costRetry is the wait when a finished run has no cost yet.
	costRetry    = 10 * time.Minute
	checkBatch   = 50
	checkWorkers = 8
)

// Problems that an operator must resolve.
const (
	ProblemMissing = "The run no longer exists at Apify and its cost is unknown."
)

// Spend is an SQL expression over the table runs: what a run has cost or may
// still cost. Only a final cost is below what was reserved or seen before.
const Spend = `CASE
	WHEN state = 'start_failed' THEN 0
	WHEN state = 'finished' AND cost_micros IS NOT NULL THEN cost_micros
	ELSE greatest(reserved_micros, observed_micros, cost_micros) END`

// family is an SQL condition over the table runs: the runs of the account $1
// and of the one-off tokens that it pays for.
const family = `account_id IN (SELECT id FROM accounts WHERE id = $1 OR pool_id = $1)`

// payer returns the account that has the budget and the bill of another one.
func payer(ctx context.Context, db store.DB, account string) (string, error) {
	var id string
	err := db.QueryRow(ctx, "SELECT coalesce(pool_id, id)::text FROM accounts WHERE id = $1", account).Scan(&id)
	return id, store.Translate(err)
}

// MonthSpend returns what a paying account has spent this UTC month plus what
// its open runs may still cost. It leaves out the run row in except.
func MonthSpend(ctx context.Context, db store.DB, account, except string) (int64, error) {
	var n int64
	err := db.QueryRow(ctx, `SELECT coalesce(sum(`+Spend+`), 0)::bigint
		FROM runs WHERE `+family+` AND counted_at >= date_trunc('month', now(), 'UTC') AND id::text <> $2`, account, except).Scan(&n)
	return n, err
}

// Budget is the month of a paying account. All its keys and tokens share it.
type Budget struct {
	LimitMicros int64
	// LeftMicros is what new runs may cost, after what open ones hold.
	LeftMicros int64
	// ResetsAt is the start of the next UTC month.
	ResetsAt time.Time
}

// MonthBudget returns the budget of a paying account.
func MonthBudget(ctx context.Context, db store.DB, account string) (*Budget, error) {
	b := &Budget{}
	err := db.QueryRow(ctx, "SELECT spend_limit_micros, "+monthEnd+" FROM accounts WHERE id = $1", account).Scan(&b.LimitMicros, &b.ResetsAt)
	if err != nil {
		return nil, store.Translate(err)
	}
	spent, err := MonthSpend(ctx, db, account, "")
	b.LeftMicros = max(0, b.LimitMicros-spent)
	return b, err
}

const monthEnd = "date_trunc('month', now(), 'UTC') + interval '1 month'"

// NextMonth returns when every budget starts again.
func NextMonth(ctx context.Context, db store.DB) (time.Time, error) {
	var t time.Time
	err := db.QueryRow(ctx, "SELECT "+monthEnd).Scan(&t)
	return t, err
}

// budget is what a paying account allows at the moment. It can change at once
// unless lockBudget read it.
type budget struct {
	payer string
	month int64
	// run is the most that one run of the caller's key may cost.
	run int64
}

// lockBudget locks the account that pays for another one, and reads the limits
// for the caller's key. Limits from before the lock can be out of date, because
// whoever held it may have changed them.
func (s *Service) lockBudget(ctx context.Context, tx pgx.Tx, account, key string) (*budget, error) {
	return s.readBudget(ctx, tx, account, key, "FOR NO KEY UPDATE")
}

// readBudget reads the same limits with a locking clause, or without a lock when
// that is empty.
func (s *Service) readBudget(ctx context.Context, db store.DB, account, key, lock string) (*budget, error) {
	b := &budget{}
	var status string
	err := db.QueryRow(ctx, `SELECT id::text, status, spend_limit_micros, coalesce(run_max_micros, $2) FROM accounts
		WHERE id = (SELECT coalesce(pool_id, id) FROM accounts WHERE id = $1) `+lock, account, s.RunMaxMicros).Scan(&b.payer, &status, &b.month, &b.run)
	if err != nil {
		return nil, store.Translate(err)
	}
	if status != store.AccountActive {
		return nil, ErrSuspended
	}
	if key == "" {
		return b, nil
	}
	// A statement of its own, so that it sees what the lock waited for.
	err = db.QueryRow(ctx, "SELECT least($2, run_max_micros) FROM api_keys WHERE id = $1", key, b.run).Scan(&b.run)
	return b, store.Translate(err)
}

// room returns the most that a new run may cost, or why there can be none. The
// run reserves at least what least says, so that has to fit too.
func room(ctx context.Context, db store.DB, b *budget, key string, least int64) (int64, error) {
	spent, err := MonthSpend(ctx, db, b.payer, "")
	if err != nil {
		return 0, err
	}
	n := min(b.run, b.month-spent)
	if n <= 0 || least > b.month-spent {
		return 0, ErrOverLimit
	}
	left, limited, err := keyLeft(ctx, db, key, "", true)
	if err != nil {
		return 0, err
	}
	if limited {
		if n = min(n, left); n <= 0 || least > left {
			return 0, ErrKeyLimit
		}
	}
	if least > b.run {
		return 0, ErrRunRoom
	}
	return n, nil
}

// CheckRoom refuses a caller who has nothing left for a new run, before any
// work is done for it. It takes no lock, so Begin still decides. Writes to
// storages ask the same, and there nothing else decides.
func (s *Service) CheckRoom(ctx context.Context, account, key string) error {
	b, err := s.readBudget(ctx, s.Store.Pool, account, key, "")
	if err != nil {
		return err
	}
	_, err = room(ctx, s.Store.Pool, b, key, 0)
	return err
}

// schedule decides when to read a run again, and records its cost when due.
// Only the worker may put a check off, since it does the work of the check.
func (s *Service) schedule(ctx context.Context, tx pgx.Tx, row, account string, run *apify.Run, finished *time.Time, worker bool) error {
	now := time.Now()
	var reopened *time.Time
	if err := tx.QueryRow(ctx, "SELECT reopened_at FROM runs WHERE id = $1", row).Scan(&reopened); err != nil {
		return err
	}
	if finished != nil && reopened != nil && finished.Before(*reopened) {
		// This may be a copy from before the run started again. Counting from
		// then makes sure that the run is read again.
		finished = reopened
	}
	if finished == nil {
		return recheck(ctx, tx, row, now.Add(s.PollEvery), worker)
	}
	stage := 0
	for stage < len(s.SettleDelays) && !finished.Add(s.SettleDelays[stage]).After(now) {
		stage++
	}
	var next *time.Time
	if stage < len(s.SettleDelays) {
		at := finished.Add(s.SettleDelays[stage])
		next = &at
	}
	if stage > 0 || len(s.SettleDelays) == 0 {
		cost, err := run.CostMicros()
		if err != nil {
			s.Log.Warn("run has no usable cost yet", "apify_run", run.ID, "err", err)
			return recheck(ctx, tx, row, now.Add(costRetry), worker)
		} else if err := setCost(ctx, tx, row, account, cost); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "UPDATE runs SET check_at = $2, problem = '' WHERE id = $1", row, next)
	return err
}

func recheck(ctx context.Context, tx pgx.Tx, row string, at time.Time, worker bool) error {
	_, err := tx.Exec(ctx, "UPDATE runs SET check_at = CASE WHEN $3 THEN $2 ELSE least(check_at, $2) END, problem = '' WHERE id = $1", row, at, worker)
	return err
}

// setCost records a new cost and bills only the difference. The caller holds
// the lock on the run. Apify can charge more than a run was allowed, but the
// organization agreed to the limit of the key, so the rest stays unbilled. A run
// that belongs to another organization, or maybe does, only gets its cost.
func setCost(ctx context.Context, tx pgx.Tx, row, account string, cost int64) error {
	var old *int64
	var known int64
	var bills bool
	if err := tx.QueryRow(ctx, "SELECT cost_micros, "+booked+", "+billable+" FROM runs WHERE id = $1", row).Scan(&old, &known, &bills); err != nil {
		return err
	}
	if !bills {
		_, err := tx.Exec(ctx, "UPDATE runs SET cost_micros = $2, observed_micros = $2 WHERE id = $1", row, cost)
		return err
	}
	kind, delta := "usage", cost-known
	if old != nil {
		kind = "adjustment"
	}
	account, err := payer(ctx, tx, account)
	if err != nil {
		return err
	}
	bill := func(kind string, amount int64, note string) error {
		if amount == 0 {
			return nil
		}
		_, err := tx.Exec(ctx, "INSERT INTO ledger_entries (account_id, kind, amount_micros, run_id, note) VALUES ($1, $2, $3, $4, $5)", account, kind, amount, row, note)
		return err
	}
	// The key's row makes its runs settle one after the other, so that each
	// sees what the others were billed.
	var key string
	var limit *int64
	err = tx.QueryRow(ctx, "SELECT id::text, max_spend_micros FROM api_keys WHERE id = (SELECT api_key_id FROM runs WHERE id = $1) FOR NO KEY UPDATE", row).Scan(&key, &limit)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := bill(kind, delta, ""); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE runs SET cost_micros = $2, observed_micros = $2 WHERE id = $1", row, cost); err != nil {
		return err
	}
	if limit == nil {
		return nil
	}
	var total, billed int64
	err = tx.QueryRow(ctx, `SELECT (SELECT coalesce(sum(CASE WHEN `+billable+` THEN cost_micros ELSE `+booked+` END), 0)::bigint FROM runs WHERE api_key_id = $1), `+Billed, key).Scan(&total, &billed)
	if err != nil {
		return err
	}
	return bill("excess", min(total, *limit)-billed, "above the spending limit of the key, not billed")
}

// Billed is an SQL expression: what the runs of the key $1 were billed.
const Billed = `(SELECT coalesce(sum(l.amount_micros), 0)::bigint FROM ledger_entries l JOIN runs r ON r.id = l.run_id WHERE r.api_key_id = $1)`

// Unbilled is an SQL expression: what the runs of the key $1 cost above its
// limit.
const Unbilled = `(SELECT coalesce(-sum(l.amount_micros), 0)::bigint FROM ledger_entries l JOIN runs r ON r.id = l.run_id WHERE r.api_key_id = $1 AND l.kind = 'excess')`

// Settled reports whether the cost of a run is final.
func (s *Service) Settled(ctx context.Context, apifyRunID string) (bool, error) {
	var ok bool
	err := s.Store.Pool.QueryRow(ctx, `SELECT state = 'finished' AND check_at IS NULL AND problem = '' AND cost_micros IS NOT NULL
		FROM runs WHERE apify_run_id = $1`, apifyRunID).Scan(&ok)
	return ok, store.Translate(err)
}

// ResolveCost sets the cost of a run that upstream can no longer report.
func (s *Service) ResolveCost(ctx context.Context, apifyRunID string, cost int64) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var row, account string
		err := tx.QueryRow(ctx, "SELECT id, account_id FROM runs WHERE apify_run_id = $1 AND problem <> '' FOR UPDATE", apifyRunID).Scan(&row, &account)
		if err != nil {
			return store.Translate(err)
		}
		if err := setCost(ctx, tx, row, account, cost); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE runs SET problem = '', check_at = NULL WHERE id = $1", row)
		return err
	})
}

// CheckDue reads every due run upstream: to see whether it ended, to record
// its cost, and to stop it when it costs more than it may. Several workers can
// run at once. Runs that those runs have started are found here too, and
// checked at once.
func (s *Service) CheckDue(ctx context.Context) (int, error) {
	total, err := s.checkDue(ctx)
	if err != nil {
		return total, err
	}
	// The checks come first, because a slow list must not hold them up.
	if err := s.findChildren(ctx); err != nil && ctx.Err() == nil {
		s.Log.Warn("the look for child runs is not complete; it will be repeated", "err", err)
	}
	n, err := s.checkDue(ctx)
	return total + n, err
}

func (s *Service) checkDue(ctx context.Context) (int, error) {
	total := 0
	for ctx.Err() == nil {
		rows, err := s.Store.Pool.Query(ctx, `UPDATE runs SET check_at = now() + make_interval(secs => $1) WHERE id IN (
				SELECT id FROM runs WHERE check_at <= now() AND apify_run_id IS NOT NULL ORDER BY check_at LIMIT $2 FOR UPDATE SKIP LOCKED)
			RETURNING apify_run_id`, lease.Seconds(), checkBatch)
		if err != nil {
			return total, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return total, err
		}
		each(ids, func(id string) {
			if err := s.check(ctx, id); err != nil {
				s.Log.Warn("run check failed; it will be tried again", "apify_run", id, "err", err)
			}
		})
		if total += len(ids); len(ids) < checkBatch {
			break
		}
	}
	return total, ctx.Err()
}

func (s *Service) check(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	run, err := s.Client.Run(ctx, id, 0)
	if apify.IsStatus(err, http.StatusNotFound) {
		return s.vanished(ctx, id)
	}
	if err != nil {
		return err
	}
	if err := s.record(ctx, run, true); err != nil {
		return err
	}
	if run.Terminal() {
		return nil
	}
	cost, err := run.CostMicros()
	if err != nil {
		// Costs of running runs are best effort. An unknown one is not zero, so
		// the run needs more left than what it was seen to cost.
		if err := s.Store.Pool.QueryRow(ctx, "SELECT greatest(observed_micros, cost_micros) + 1 FROM runs WHERE apify_run_id = $1", id).Scan(&cost); err != nil {
			return err
		}
	}
	limit, ok, err := s.costLimit(ctx, id)
	if err != nil || !ok || cost <= limit {
		return err
	}
	// Apify enforces the charge limit only for some pricing models.
	s.Log.Warn("aborting a run that costs more than its limit", "apify_run", id, "cost_micros", cost, "limit_micros", limit)
	resp, err := s.Client.Exchange(ctx, http.MethodPost, "/v2/actor-runs/"+url.PathEscape(id)+"/abort", nil, nil, nil)
	if err != nil {
		return err
	}
	if resp.Status/100 != 2 {
		return &apify.Error{Response: *resp}
	}
	return nil
}

// costLimit returns the most that a running run may cost. It reports false for
// a run that an operator assigned, since the account did not start it.
func (s *Service) costLimit(ctx context.Context, id string) (int64, bool, error) {
	var row, account, key string
	var limit, budget int64
	var child bool
	err := s.Store.Pool.QueryRow(ctx, `SELECT r.id, coalesce(r.api_key_id::text, ''), `+chargeLimit+`, r.parent_run_id IS NOT NULL, p.id, p.spend_limit_micros
		FROM runs r JOIN accounts a ON a.id = r.account_id JOIN accounts p ON p.id = coalesce(a.pool_id, a.id) WHERE r.apify_run_id = $1`, id).Scan(&row, &key, &limit, &child, &account, &budget)
	if err != nil || (limit == 0 && !child) {
		return 0, false, err
	}
	if limit == 0 {
		// A run started by another run has no reservation. It may use what is
		// left of the month.
		spent, err := MonthSpend(ctx, s.Store.Pool, account, row)
		if err != nil {
			return 0, false, err
		}
		limit = budget - spent
	}
	// A run and those that it started share its limit.
	shared, limited, err := runLeft(ctx, s.Store.Pool, row)
	if err != nil {
		return 0, false, err
	}
	if limited {
		limit = min(limit, shared)
	}
	// Runs without a reservation can use up what a limited key had left for
	// the ones that have one.
	left, limited, err := keyLeft(ctx, s.Store.Pool, key, row, false)
	if limited {
		limit = min(limit, left)
	}
	return limit, true, err
}

// maxRefresh bounds the upstream requests for one list.
const maxRefresh = 20

// Refresh reads an account's newest running runs, so that lists show their
// current status.
func (s *Service) Refresh(ctx context.Context, account string) error {
	rows, err := s.Store.Pool.Query(ctx, `SELECT apify_run_id FROM runs WHERE account_id = $1 AND state = 'running'
		ORDER BY started_at DESC LIMIT $2`, account, maxRefresh)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			run, err := s.Client.Run(ctx, id, 0)
			if err == nil {
				err = s.Observe(ctx, run)
			}
			if err != nil {
				s.Log.Warn("run could not be refreshed", "apify_run", id, "err", err)
			}
		})
	}
	wg.Wait()
	return nil
}

// vanished handles a run that upstream does not know any more.
func (s *Service) vanished(ctx context.Context, id string) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		if err := invalidate(ctx, tx, id); err != nil {
			return err
		}
		// A cost read after the end stays final. Anything else is a guess.
		_, err := tx.Exec(ctx, `UPDATE runs SET check_at = NULL,
				problem = CASE WHEN state = 'finished' AND cost_micros IS NOT NULL THEN '' ELSE $2 END,
				state = 'finished', finished_at = coalesce(finished_at, now()) WHERE apify_run_id = $1`, id, ProblemMissing)
		return err
	})
}

// Resurrect reserves budget for a finished run that starts again, and returns
// its new total charge limit. The limit includes what the run has cost so far.
// Like a start, the run reserves what it can spend between two checks even if
// the limit is lower, and counts as one more open run. The key is the caller's.
// Zero for memoryMB keeps the memory that the run had.
func (s *Service) Resurrect(ctx context.Context, apifyRunID, key string, requested, memoryMB int64) (int64, error) {
	var limit int64
	err := s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var row, account, owner string
		err := tx.QueryRow(ctx, "SELECT id, account_id, coalesce(api_key_id::text, '') FROM runs WHERE apify_run_id = $1", apifyRunID).Scan(&row, &account, &owner)
		if err != nil {
			return store.Translate(err)
		}
		b, err := s.lockBudget(ctx, tx, account, key)
		if err != nil {
			return err
		}
		if err := ownKey(ctx, tx, key, owner); err != nil {
			return err
		}
		var cost int64
		var bills, open bool
		var memory *int64
		if err := tx.QueryRow(ctx, "SELECT greatest(cost_micros, observed_micros), memory_mb, "+openRun+", "+billable+" FROM runs WHERE id = $1 FOR UPDATE", row).Scan(&cost, &memory, &open, &bills); err != nil {
			return err
		}
		if !bills {
			return ErrPayer
		}
		others, err := MonthSpend(ctx, tx, b.payer, row)
		if err != nil {
			return err
		}
		left, limited, err := keyLeft(ctx, tx, owner, row, false)
		if err != nil {
			return err
		}
		limit = cost + b.run
		if requested > 0 {
			limit = min(limit, requested)
		}
		if memoryMB <= 0 {
			memoryMB = deref(memory)
		}
		least := s.MinReserve(memoryMB)
		if limit = min(limit, b.month-others); limit <= cost || cost+least > b.month-others {
			return ErrOverLimit
		}
		if limited {
			if limit = min(limit, left); limit <= cost || cost+least > left {
				return ErrKeyLimit
			}
		}
		if least > b.run {
			return ErrRunRoom
		}
		if !open {
			if err := s.roomForRun(ctx, tx, b.payer, owner, row); err != nil {
				return err
			}
		}
		if err := invalidate(ctx, tx, apifyRunID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE runs SET state = 'running', finished_at = NULL, reserved_micros = $2, limit_micros = $4, memory_mb = nullif($5::bigint, 0), counted_at = now(), reopened_at = now(),
			check_at = now() + make_interval(secs => $3), problem = '' WHERE id = $1`, row, max(limit, cost+least), s.PollEvery.Seconds(), limit, memoryMB)
		return err
	})
	return limit, err
}

var errIncomplete = errors.New("the run list is incomplete")
