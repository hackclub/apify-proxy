// Package runs starts Actor runs and keeps a durable record of each one.
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/grace"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/policy"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// Run states in the database.
const (
	StateStarting    = "starting"
	StateRunning     = "running"
	StateFinished    = "finished"
	StateUncertain   = "uncertain"
	StateStartFailed = "start_failed"
)

// TokenMarker precedes the start token in the User-Agent.
const TokenMarker = "apify-proxy-run/"

var (
	// ErrSuspended refuses a start for a suspended account.
	ErrSuspended = errors.New("account is suspended")
	// ErrOverLimit refuses a start that the monthly limit has no room for.
	ErrOverLimit = errors.New("monthly spend limit reached")
	// ErrKeyLimit refuses a start that the key's own limit has no room for.
	ErrKeyLimit = errors.New("spend limit of the key reached")
	// ErrRunLimit refuses to continue a run that has used up its own limit, or
	// that may cost more than a run may now.
	ErrRunLimit = errors.New("charge limit of the run reached")
	// ErrRunRoom refuses a run whose memory needs a higher reservation than the
	// limit per run allows.
	ErrRunRoom = errors.New("the limit per run is too low for the run")
	// ErrKeyRuns refuses a run for a key that has as many open ones as it may.
	ErrKeyRuns = errors.New("the key has too many open runs")
	// ErrAccountRuns does the same for everything that an account pays for.
	ErrAccountRuns = errors.New("the account has too many open runs")
	// ErrKeyEnded refuses a start for a key that was revoked or has expired.
	ErrKeyEnded = errors.New("the key was revoked or has expired")
	// ErrOtherKey keeps a limited key from spending on the account of another.
	ErrOtherKey = errors.New("the run was started with another key")
	// ErrUnconfirmed reports a start whose outcome is unknown.
	ErrUnconfirmed = errors.New("the run may have started, but Apify did not confirm it")
	// ErrInFlight reports that an equal run is already in flight.
	ErrInFlight = errors.New("an equal run is in flight")
)

// Service records runs.
type Service struct {
	Store  *store.Store
	Client *apify.Client
	Log    *slog.Logger
	// RunMaxMicros is the charge limit of a run unless the account has its own.
	RunMaxMicros int64
	// SettleDelays are the times after the end of a run at which its cost is
	// read. Apify can correct a cost for some time. The last one is final.
	SettleDelays []time.Duration
	// PollEvery is how often running runs are read.
	PollEvery time.Duration
	// WorkerEvery is the pause between two looks for runs that are due.
	WorkerEvery time.Duration
	// ReserveMicros is what a run reserves at least for each GB of its memory
	// and each hour between two checks. See MinReserve.
	ReserveMicros int64
	// MaxOpenPerKey and MaxOpenPerAccount limit the open runs of a key and of
	// everything that an account pays for. Zero means no limit.
	MaxOpenPerKey, MaxOpenPerAccount int64
	// Grace holds the work that goes on after a client left.
	Grace *grace.Group

	listPage int // for tests
}

// Spec describes a run to start.
type Spec struct {
	AccountID, KeyID string
	ActorID, TaskID  string
	// MaxMicros is the charge limit of the run. The limits that the account and
	// the key have when it starts can lower it.
	MaxMicros int64
	// MemoryMB is the memory of the run, or zero when it is not known.
	MemoryMB int64
	// CacheKey shares the result with equal requests. Nil keeps it private.
	CacheKey []byte
	// Refresh takes the key over from an equal run that holds it.
	Refresh bool
}

// Pending is a recorded start that has not been sent yet.
type Pending struct {
	ID    string
	Token string
	// MaxMicros is the charge limit that fits the account's budget. It is never
	// above what was asked for, even if the run reserves more.
	MaxMicros int64
}

// Begin records the intent to start a run, before anything is sent.
func (s *Service) Begin(ctx context.Context, spec Spec) (*Pending, error) {
	token, err := secret.Random(18)
	if err != nil {
		return nil, err
	}
	p := &Pending{Token: token}
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		// The lock makes concurrent starts see each other's reservations.
		b, err := s.lockBudget(ctx, tx, spec.AccountID, spec.KeyID)
		if err != nil {
			return err
		}
		least := s.MinReserve(spec.MemoryMB)
		// Every start with this key holds the same lock on the account, so
		// concurrent ones cannot both use what is left of the key's limit.
		left, err := room(ctx, tx, b, spec.KeyID, least)
		if err != nil {
			return err
		}
		if p.MaxMicros = min(spec.MaxMicros, left); p.MaxMicros <= 0 {
			return ErrOverLimit
		}
		if err := s.roomForRun(ctx, tx, b.payer, spec.KeyID, ""); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO runs (account_id, api_key_id, actor_id, task_id, state, start_token, reserved_micros, limit_micros, memory_mb, payer_org_id)
			VALUES ($1, $2, $3, $4, 'starting', $5, $6, $8, nullif($9::bigint, 0), (SELECT coalesce(hcb_org_id, '') FROM accounts WHERE id = $7)) RETURNING id`,
			spec.AccountID, spec.KeyID, spec.ActorID, spec.TaskID, token, max(p.MaxMicros, least), b.payer, p.MaxMicros, max(0, spec.MemoryMB)).Scan(&p.ID)
		// A run with less budget than asked for can stop early, so its result
		// is not for others.
		if err != nil || spec.CacheKey == nil || p.MaxMicros < spec.MaxMicros {
			return err
		}
		if spec.Refresh {
			if _, err := tx.Exec(ctx, "UPDATE cache_entries SET state = 'dead' WHERE key = $1 AND state = 'pending'", spec.CacheKey); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, "INSERT INTO cache_entries (key, run_id) VALUES ($1, $2) ON CONFLICT (key) WHERE state = 'pending' DO NOTHING", spec.CacheKey, p.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrInFlight
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// Launch sends a recorded start. It returns the upstream response, and the run
// when one started. It returns early when ctx ends, but the request goes on,
// because a run that started must be recorded even if nobody waits for it.
func (s *Service) Launch(ctx context.Context, p *Pending, path string, query url.Values, header http.Header, body []byte) (*apify.Run, *apify.Response, error) {
	if err := ctx.Err(); err != nil {
		record, cancel := s.Grace.Record(ctx)
		defer cancel()
		return nil, nil, errors.Join(err, s.settleStart(record, p, StateStartFailed, "the client left before the start"))
	}
	type answer struct {
		run  *apify.Run
		resp *apify.Response
	}
	done := make(chan answer, 1)
	err := s.Grace.Do(ctx, 90*time.Second, func(ctx context.Context) error {
		run, resp, err := s.launch(ctx, p, path, query, header, body)
		done <- answer{run, resp}
		return err
	})
	select {
	case a := <-done:
		return a.run, a.resp, err
	default:
		return nil, nil, err
	}
}

func (s *Service) launch(ctx context.Context, p *Pending, path string, query url.Values, header http.Header, body []byte) (*apify.Run, *apify.Response, error) {
	query = maps.Clone(query)
	query.Set("maxTotalChargeUsd", money.USD(p.MaxMicros))
	h := header.Clone()
	agent := h.Get("User-Agent")
	if agent != "" {
		agent += " "
	}
	h.Set("User-Agent", agent+TokenMarker+p.Token)
	resp, err := s.Client.Exchange(ctx, http.MethodPost, path, query, h, body)
	ctx, cancel := s.Grace.Record(ctx)
	defer cancel()
	if err != nil {
		if NeverSent(err) {
			return nil, nil, errors.Join(err, s.settleStart(ctx, p, StateStartFailed, "could not connect"))
		}
		s.Log.Error("run start is uncertain", "run", p.ID, "err", err)
		return nil, nil, errors.Join(ErrUnconfirmed, s.settleStart(ctx, p, StateUncertain, "no answer"))
	}
	if resp.Status/100 == 4 && resp.Status != http.StatusRequestTimeout {
		return nil, resp, s.settleStart(ctx, p, StateStartFailed, http.StatusText(resp.Status))
	}
	if resp.Status/100 != 2 {
		s.Log.Error("run start is uncertain", "run", p.ID, "status", resp.Status)
		return nil, resp, s.settleStart(ctx, p, StateUncertain, http.StatusText(resp.Status))
	}
	var run apify.Run
	err = apify.DecodeData(resp.Body, &run)
	if err == nil {
		err = run.Validate()
	}
	if err != nil {
		s.Log.Error("run start is uncertain", "run", p.ID, "err", err)
		return nil, nil, errors.Join(ErrUnconfirmed, s.settleStart(ctx, p, StateUncertain, "unreadable answer"))
	}
	if err := s.attach(ctx, p.ID, &run); err != nil {
		// The row stays "starting" and recovery will match it by token.
		s.Log.Error("started run could not be recorded", "run", p.ID, "apify_run", run.ID, "err", err)
		return nil, nil, ErrUnconfirmed
	}
	return &run, resp, nil
}

// NeverSent reports that the connection failed before any request was sent.
func NeverSent(err error) bool {
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
		return true
	}
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

func (s *Service) settleStart(ctx context.Context, p *Pending, state, reason string) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE runs SET state = $2, last_error = $3 WHERE id = $1 AND state = 'starting'", p.ID, state, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE cache_entries SET state = 'dead' WHERE run_id = $1", p.ID)
		return err
	})
}

// Invalidate ends the sharing of a run that its owner changes: the cache
// forgets it, and accounts that read it through the cache lose access. It has
// to come before the change.
func (s *Service) Invalidate(ctx context.Context, apifyRunID string) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error { return invalidate(ctx, tx, apifyRunID) })
}

// InvalidateStorage does the same for the run that has this default storage.
func (s *Service) InvalidateStorage(ctx context.Context, kind, id string) error {
	var which string
	switch kind {
	case policy.Dataset:
		which = "dataset_id = $1"
	case policy.KeyValueStore:
		which = "store_id = $1"
	case policy.RequestQueue:
		// Look up the queue by its primary key. Only datasets and stores
		// have indexes on the runs table.
		which = "id = (SELECT run_id FROM resources WHERE kind = 'request-queue' AND id = $1)"
	default:
		return errors.New("unknown storage kind")
	}
	return s.Store.InTx(ctx, func(tx pgx.Tx) error { return unshare(ctx, tx, which, id) })
}

func invalidate(ctx context.Context, tx pgx.Tx, apifyRunID string) error {
	return unshare(ctx, tx, "apify_run_id = $1", apifyRunID)
}

func unshare(ctx context.Context, tx pgx.Tx, which, arg string) error {
	// The new version rejects hits that were found but not used yet.
	rows, err := tx.Query(ctx, `UPDATE runs r SET result_version = result_version + 1 WHERE (`+which+`)
		AND (EXISTS (SELECT 1 FROM cache_entries WHERE run_id = r.id) OR EXISTS (SELECT 1 FROM resource_grants WHERE cached_run = r.id)) RETURNING id::text`, arg)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE cache_entries SET state = 'dead' WHERE state <> 'dead' AND run_id = ANY ($1::uuid[])", ids); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM resource_grants WHERE cached_run = ANY ($1::uuid[])", ids)
	return err
}

// attach links a recorded start to its upstream run.
func (s *Service) attach(ctx context.Context, rowID string, run *apify.Run) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var have *string
		if err := tx.QueryRow(ctx, "SELECT apify_run_id FROM runs WHERE id = $1 FOR UPDATE", rowID).Scan(&have); err != nil {
			return store.Translate(err)
		}
		if have != nil {
			if *have != run.ID {
				return store.ErrConflict
			}
			// The start and the reconciler can both get here. The second one may
			// hold an old copy of the run.
			return nil
		}
		_, err := tx.Exec(ctx, "UPDATE runs SET apify_run_id = $2, state = 'running', last_error = '' WHERE id = $1", rowID, run.ID)
		if err != nil {
			return store.Translate(err)
		}
		return s.observe(ctx, tx, run, false)
	})
}

// Observe updates the record from a run object that upstream returned. It
// never puts off the worker's next check.
func (s *Service) Observe(ctx context.Context, run *apify.Run) error {
	return s.record(ctx, run, false)
}

func (s *Service) record(ctx context.Context, run *apify.Run, worker bool) error {
	return s.Grace.Do(ctx, 15*time.Second, func(ctx context.Context) error {
		return s.Store.InTx(ctx, func(tx pgx.Tx) error { return s.observe(ctx, tx, run, worker) })
	})
}

func (s *Service) observe(ctx context.Context, tx pgx.Tx, run *apify.Run, worker bool) error {
	if err := run.Validate(); err != nil {
		return err
	}
	var row, account, state string
	var ended *time.Time
	err := tx.QueryRow(ctx, "SELECT id, account_id, state, finished_at FROM runs WHERE apify_run_id = $1 FOR UPDATE", run.ID).Scan(&row, &account, &state, &ended)
	if err != nil {
		return store.Translate(err)
	}
	next := StateRunning
	var finished *time.Time
	if run.Terminal() {
		next = StateFinished
		finished = run.FinishedAt
		if finished == nil && state == StateFinished {
			// Counting from the first sight of the end lets the bill settle.
			// Starting the run again clears it.
			finished = ended
		}
		if finished == nil {
			now := time.Now()
			finished = &now
		}
	}
	var seen int64 // the cost of a running run is best effort
	if n, err := run.CostMicros(); err == nil {
		seen = n
	}
	snapshot, err := json.Marshal(tenant.RunSnapshot(run))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE runs SET state = $2, apify_status = $3, snapshot = $4,
			actor_id = coalesce(nullif($5, ''), actor_id), dataset_id = $6, store_id = $7, queue_id = $8,
			started_at = coalesce($9, started_at, now()), finished_at = $10, observed_micros = greatest(observed_micros, $11),
			memory_mb = coalesce(nullif($12::bigint, 0), memory_mb) WHERE id = $1`,
		row, next, run.Status, snapshot, run.ActID, run.DefaultDatasetID, run.DefaultKeyValueStoreID, run.DefaultRequestQueueID, run.StartedAt, finished, seen, run.Options.Memory.MB())
	if err != nil {
		return err
	}
	if err := s.schedule(ctx, tx, row, account, run, finished, worker); err != nil {
		return err
	}
	if state == StateFinished || run.DefaultDatasetID == "" {
		return nil
	}
	for kind, id := range map[string]string{
		policy.Dataset: run.DefaultDatasetID, policy.KeyValueStore: run.DefaultKeyValueStoreID, policy.RequestQueue: run.DefaultRequestQueueID,
	} {
		if id == "" {
			continue
		}
		snap := map[string]any{"id": id, "name": nil, "createdAt": run.StartedAt, "actId": run.ActID, "actRunId": run.ID}
		// Only the first sighting counts: a storage named later keeps its name.
		_, err := tx.Exec(ctx, `INSERT INTO resources (kind, id, account_id, run_id, snapshot) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (kind, id) DO NOTHING`, kind, id, account, row, snap)
		if err != nil {
			return err
		}
	}
	return nil
}

// Reopen marks a run as running before an operation that keeps it going, so
// that a crash in between cannot hide the extra cost. The key is the caller's.
//
// Apify keeps the charge limit that the run had, so the proxy cannot lower it
// here as Resurrect does. A run that ended gets its whole limit back, which has
// to fit what the month, the key and the limit per run have room for now. Like a
// start, it reserves what it can spend between two checks even if its limit is
// lower, and counts as one more open run. A run that is still going holds its
// limit already. It only needs something left to spend.
func (s *Service) Reopen(ctx context.Context, apifyRunID, key string) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var row, account, owner string
		err := tx.QueryRow(ctx, "SELECT id, account_id, coalesce(api_key_id::text, '') FROM runs WHERE apify_run_id = $1", apifyRunID).
			Scan(&row, &account, &owner)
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
		var reserved, limit, known int64
		var memory *int64
		var open, again, bills bool
		// The cost of a run from an earlier month counts for this one from now
		// on, so it has to fit too.
		err = tx.QueryRow(ctx, `SELECT reserved_micros, `+chargeLimit+`, memory_mb, greatest(observed_micros, cost_micros), state <> 'finished', state = 'finished' OR counted_at < date_trunc('month', now(), 'UTC'), `+billable+`
			FROM runs WHERE id = $1 FOR UPDATE`, row).Scan(&reserved, &limit, &memory, &known, &open, &again, &bills)
		if err != nil {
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
		if !limited {
			left = math.MaxInt64
		}
		// A run that is still going shares its limit with those it started.
		shared, sharing, err := runLeft(ctx, tx, row)
		if err != nil {
			return err
		}
		month := b.month - others
		if again && limit == 0 {
			// A run that another run started never had a limit of its own.
			limit = max(0, min(known+b.run, month, left))
			reserved = limit
		}
		var least int64
		if !open {
			least = s.MinReserve(deref(memory))
			reserved = max(limit, known+least)
		}
		need := known + 1
		if again {
			need = max(need, reserved)
		}
		switch {
		case need > month:
			return ErrOverLimit
		case need > left:
			return ErrKeyLimit
		case limit > 0 && known >= limit, open && sharing && known >= shared:
			return ErrRunLimit
		case again && limit-known > b.run:
			return ErrRunLimit
		case least > b.run:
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
		_, err = tx.Exec(ctx, `UPDATE runs SET state = 'running', finished_at = NULL, reopened_at = now(), reserved_micros = $3, limit_micros = $5,
			counted_at = CASE WHEN $4 THEN now() ELSE counted_at END, check_at = now() + make_interval(secs => $2) WHERE id = $1`, row, s.PollEvery.Seconds(), reserved, again, limit)
		return err
	})
}

// deref returns zero for a value that is not known.
func deref(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
