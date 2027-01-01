// Package runs starts Actor runs and keeps a durable record of each one.
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"

	"apify-proxy/internal/apify"
	"apify-proxy/internal/policy"
	"apify-proxy/internal/secret"
	"apify-proxy/internal/store"
	"apify-proxy/internal/tenant"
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
}

// Spec describes a run to start.
type Spec struct {
	AccountID, KeyID string
	ActorID, TaskID  string
	// CacheKey shares the result with equal requests. Nil keeps it private.
	CacheKey []byte
	// Refresh takes the key over from an equal run that holds it.
	Refresh bool
}

// Pending is a recorded start that has not been sent yet.
type Pending struct {
	ID    string
	Token string
	Spec  Spec
}

// detach keeps bookkeeping alive when the client leaves.
func detach(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// Begin records the intent to start a run, before anything is sent.
func (s *Service) Begin(ctx context.Context, spec Spec) (*Pending, error) {
	token, err := secret.Random(18)
	if err != nil {
		return nil, err
	}
	p := &Pending{Token: token, Spec: spec}
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, "SELECT status FROM accounts WHERE id = $1 FOR UPDATE", spec.AccountID).Scan(&status); err != nil {
			return store.Translate(err)
		}
		if status != store.AccountActive {
			return ErrSuspended
		}
		err := tx.QueryRow(ctx, `INSERT INTO runs (account_id, api_key_id, actor_id, task_id, state, start_token)
			VALUES ($1, $2, $3, $4, 'starting', $5) RETURNING id`,
			spec.AccountID, spec.KeyID, spec.ActorID, spec.TaskID, token).Scan(&p.ID)
		if err != nil || spec.CacheKey == nil {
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
// when one started. The request outlives the client, because a run that
// started must be recorded even if nobody waits for the answer.
func (s *Service) Launch(ctx context.Context, p *Pending, path string, query url.Values, header http.Header, body []byte) (*apify.Run, *apify.Response, error) {
	ctx, cancel := detach(ctx, 90*time.Second)
	defer cancel()
	h := header.Clone()
	agent := h.Get("User-Agent")
	if agent != "" {
		agent += " "
	}
	h.Set("User-Agent", agent+TokenMarker+p.Token)
	resp, err := s.Client.Exchange(ctx, http.MethodPost, path, query, h, body)
	if err != nil {
		if neverSent(err) {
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

// neverSent reports that the connection failed before any request was sent.
func neverSent(err error) bool {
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

// Invalidate stops the cache from sharing a run that its owner changes.
func (s *Service) Invalidate(ctx context.Context, apifyRunID string) error {
	return invalidate(ctx, s.Store.Pool, apifyRunID)
}

func invalidate(ctx context.Context, db store.DB, apifyRunID string) error {
	_, err := db.Exec(ctx, `UPDATE cache_entries SET state = 'dead' WHERE state <> 'dead'
		AND run_id IN (SELECT id FROM runs WHERE apify_run_id = $1)`, apifyRunID)
	return err
}

// InvalidateStorage does the same for the default storages of a run.
func (s *Service) InvalidateStorage(ctx context.Context, id string) error {
	_, err := s.Store.Pool.Exec(ctx, `UPDATE cache_entries SET state = 'dead' WHERE state <> 'dead'
		AND run_id IN (SELECT id FROM runs WHERE dataset_id = $1 OR store_id = $1)`, id)
	return err
}

// attach links a recorded start to its upstream run.
func (s *Service) attach(ctx context.Context, rowID string, run *apify.Run) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE runs SET apify_run_id = $2, state = 'running', last_error = ''
			WHERE id = $1 AND apify_run_id IS NULL`, rowID, run.ID)
		if err != nil {
			return store.Translate(err)
		}
		if tag.RowsAffected() == 0 {
			return store.ErrConflict
		}
		return s.observe(ctx, tx, run)
	})
}

// Observe updates the record from a run object that upstream returned.
func (s *Service) Observe(ctx context.Context, run *apify.Run) error {
	ctx, cancel := detach(ctx, 15*time.Second)
	defer cancel()
	return s.Store.InTx(ctx, func(tx pgx.Tx) error { return s.observe(ctx, tx, run) })
}

func (s *Service) observe(ctx context.Context, tx pgx.Tx, run *apify.Run) error {
	if err := run.Validate(); err != nil {
		return err
	}
	var row, account, state string
	err := tx.QueryRow(ctx, "SELECT id, account_id, state FROM runs WHERE apify_run_id = $1 FOR UPDATE", run.ID).Scan(&row, &account, &state)
	if err != nil {
		return store.Translate(err)
	}
	next := StateRunning
	var finished *time.Time
	if run.Terminal() {
		next = StateFinished
		finished = run.FinishedAt
		if finished == nil {
			now := time.Now()
			finished = &now
		}
	}
	snapshot, err := json.Marshal(tenant.RunSnapshot(run))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE runs SET state = $2, apify_status = $3, snapshot = $4,
			actor_id = coalesce(nullif($5, ''), actor_id), dataset_id = $6, store_id = $7, queue_id = $8,
			started_at = coalesce($9, started_at, now()), finished_at = $10 WHERE id = $1`,
		row, next, run.Status, snapshot, run.ActID, run.DefaultDatasetID, run.DefaultKeyValueStoreID, run.DefaultRequestQueueID, run.StartedAt, finished)
	if err != nil {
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

// Reopen marks a run as running before an operation that restarts it, so that
// a crash in between cannot hide the extra cost.
func (s *Service) Reopen(ctx context.Context, apifyRunID string) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT a.status FROM runs r JOIN accounts a ON a.id = r.account_id
			WHERE r.apify_run_id = $1 FOR UPDATE`, apifyRunID).Scan(&status)
		if err != nil {
			return store.Translate(err)
		}
		if status != store.AccountActive {
			return ErrSuspended
		}
		if err := invalidate(ctx, tx, apifyRunID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE runs SET state = 'running', finished_at = NULL WHERE apify_run_id = $1", apifyRunID)
		return err
	})
}
