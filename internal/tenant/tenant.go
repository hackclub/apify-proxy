// Package tenant records which account owns each run and storage in the shared
// Apify account, and answers every access question from those records.
package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/policy"
	"github.com/hackclub/apify-proxy/internal/store"
)

// Access is what an account may do with a run or storage.
type Access int

// Access levels.
const (
	None Access = iota
	ReadOnly
	Owner
)

// Grant kinds other than the storage kinds in package policy.
const (
	GrantRun   = "run"
	GrantActor = "actor"
	GrantTask  = "task"
)

// Tenants answers ownership questions.
type Tenants struct{ Store *store.Store }

// fromPool is an SQL condition: one-off tokens may also use the private Actors
// and tasks that an operator granted to the account they belong to.
const fromPool = `(kind IN ('actor', 'task') AND account_id = (SELECT pool_id FROM accounts WHERE id = $1))`

// Granted reports whether the account holds a live grant.
func (t *Tenants) Granted(ctx context.Context, account, kind, id string) (bool, error) {
	var ok bool
	err := t.Store.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM resource_grants
		WHERE (account_id = $1 OR `+fromPool+`) AND kind = $2 AND resource_id = $3 AND (expires_at IS NULL OR expires_at > now()))`,
		account, kind, id).Scan(&ok)
	return ok, err
}

// Grant gives read access for good.
func Grant(ctx context.Context, db store.DB, account, kind, id string) error {
	_, err := db.Exec(ctx, `INSERT INTO resource_grants (account_id, kind, resource_id) VALUES ($1, $2, $3)
		ON CONFLICT (account_id, kind, resource_id, cached_run) DO NOTHING`, account, kind, id)
	return store.Translate(err)
}

// GrantCached gives read access to part of a cached result until expires or
// until the result changes. It never shortens a grant.
func GrantCached(ctx context.Context, db store.DB, account, kind, id, run string, expires time.Time) error {
	_, err := db.Exec(ctx, `INSERT INTO resource_grants AS g (account_id, kind, resource_id, cached_run, expires_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (account_id, kind, resource_id, cached_run) DO UPDATE SET expires_at = greatest(g.expires_at, excluded.expires_at)`, account, kind, id, run, expires)
	return store.Translate(err)
}

// Revoke removes a grant.
func (t *Tenants) Revoke(ctx context.Context, account, kind, id string) error {
	_, err := t.Store.Pool.Exec(ctx, "DELETE FROM resource_grants WHERE account_id = $1 AND kind = $2 AND resource_id = $3", account, kind, id)
	return store.Translate(err)
}

// Run returns the account's access to a run.
func (t *Tenants) Run(ctx context.Context, account, runID string) (Access, error) {
	var owner string
	err := t.Store.Pool.QueryRow(ctx, "SELECT account_id FROM runs WHERE apify_run_id = $1", runID).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return None, nil
	}
	if err != nil {
		return None, err
	}
	return t.level(ctx, account, owner, GrantRun, runID)
}

func (t *Tenants) level(ctx context.Context, account, owner, kind, id string) (Access, error) {
	if owner == account {
		return Owner, nil
	}
	ok, err := t.Granted(ctx, account, kind, id)
	if err != nil || !ok {
		return None, err
	}
	return ReadOnly, nil
}

// Storage resolves a storage ID or username~name to its ID and returns the
// account's access to it. Names only resolve for their owner.
func (t *Tenants) Storage(ctx context.Context, account, kind, ident string) (string, Access, error) {
	var id, owner string
	err := t.Store.Pool.QueryRow(ctx, "SELECT id, account_id FROM resources WHERE kind = $1 AND id = $2", kind, ident).Scan(&id, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		_, name, isName := strings.Cut(ident, "~")
		if !isName {
			return "", None, nil
		}
		err = t.Store.Pool.QueryRow(ctx, "SELECT id, account_id FROM resources WHERE kind = $1 AND name = $2 AND account_id = $3", kind, name, account).Scan(&id, &owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", None, nil
		}
	}
	if err != nil {
		return "", None, err
	}
	access, err := t.level(ctx, account, owner, kind, id)
	return id, access, err
}

// RunStorage returns the ID of a run's default storage, or "".
func (t *Tenants) RunStorage(ctx context.Context, runID, kind string) (string, error) {
	var dataset, kv, queue string
	err := t.Store.Pool.QueryRow(ctx, "SELECT dataset_id, store_id, queue_id FROM runs WHERE apify_run_id = $1", runID).Scan(&dataset, &kv, &queue)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return map[string]string{policy.Dataset: dataset, policy.KeyValueStore: kv, policy.RequestQueue: queue}[kind], nil
}

// LastRun returns the account's own latest run of an Actor or task, or "".
func (t *Tenants) LastRun(ctx context.Context, account, actorID, taskID, status, origin string) (string, error) {
	var id string
	err := t.Store.Pool.QueryRow(ctx, `SELECT apify_run_id FROM runs
		WHERE account_id = $1 AND apify_run_id IS NOT NULL AND snapshot IS NOT NULL AND ($2 = '' OR actor_id = $2) AND ($3 = '' OR task_id = $3)
		  AND ($4 = '' OR apify_status = $4) AND ($5 = '' OR snapshot->'meta'->>'origin' = $5)
		ORDER BY started_at DESC NULLS LAST, created_at DESC LIMIT 1`, account, actorID, taskID, status, origin).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ErrForeign reports a storage that exists but belongs to someone else.
var ErrForeign = errors.New("storage belongs to another account")

// AddStorage records the owner of a storage. Recording the same one again
// updates its name.
func AddStorage(ctx context.Context, db store.DB, account, kind, id, name string, run *string, snapshot any) error {
	if id == "" {
		return errors.New("storage has no id")
	}
	blob, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	tag, err := db.Exec(ctx, `INSERT INTO resources AS r (kind, id, account_id, run_id, name, snapshot)
		VALUES ($1, $2, $3, $4, nullif($5, ''), $6)
		ON CONFLICT (kind, id) DO UPDATE SET name = excluded.name, snapshot = excluded.snapshot
		WHERE r.account_id = excluded.account_id`, kind, id, account, run, name, blob)
	if err != nil {
		return store.Translate(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrForeign
	}
	return nil
}

// RenameStorage updates the recorded name after a successful change.
func (t *Tenants) RenameStorage(ctx context.Context, kind, id, name string) error {
	_, err := t.Store.Pool.Exec(ctx, `UPDATE resources SET name = nullif($3, ''),
		snapshot = jsonb_set(snapshot, '{name}', coalesce(to_jsonb(nullif($3, '')), 'null')) WHERE kind = $1 AND id = $2`, kind, id, name)
	return store.Translate(err)
}

// RemoveStorage forgets a deleted storage.
func (t *Tenants) RemoveStorage(ctx context.Context, kind, id string) error {
	return t.Store.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM resource_grants WHERE kind = $1 AND resource_id = $2", kind, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM resources WHERE kind = $1 AND id = $2", kind, id)
		return err
	})
}

// HideRun removes a deleted run from lists. Its costs stay.
func (t *Tenants) HideRun(ctx context.Context, runID string) error {
	_, err := t.Store.Pool.Exec(ctx, "UPDATE runs SET snapshot = NULL WHERE apify_run_id = $1", runID)
	return err
}

// RunSnapshot keeps the fields that run lists show.
func RunSnapshot(r *apify.Run) map[string]any {
	origin := r.Meta.Origin
	if origin == "" {
		origin = "API"
	}
	s := map[string]any{
		"id": r.ID, "actId": r.ActID, "status": r.Status, "startedAt": r.StartedAt, "finishedAt": r.FinishedAt,
		"buildId": r.BuildID, "buildNumber": r.BuildNumber, "meta": map[string]string{"origin": origin},
		"defaultDatasetId": r.DefaultDatasetID, "defaultKeyValueStoreId": r.DefaultKeyValueStoreID,
		"defaultRequestQueueId": r.DefaultRequestQueueID,
	}
	if r.ActorTaskID != "" {
		s["actorTaskId"] = r.ActorTaskID
	}
	if r.UsageTotalUSD != nil {
		s["usageTotalUsd"] = r.UsageTotalUSD
	}
	return s
}

// Page selects part of a list.
type Page struct {
	Offset, Limit int
	Desc          bool
}

// RunFilter selects runs to list.
type RunFilter struct {
	ActorID, TaskID string
	Statuses        []string
	After, Before   *time.Time
}

// Runs lists the account's own runs.
func (t *Tenants) Runs(ctx context.Context, account string, f RunFilter, p Page) (items []json.RawMessage, total int, err error) {
	return t.list(ctx, "started_at", p, `FROM runs WHERE account_id = $1 AND snapshot IS NOT NULL
		AND ($2 = '' OR actor_id = $2) AND ($3 = '' OR task_id = $3)
		AND (cardinality($4::text[]) = 0 OR apify_status = ANY ($4))
		AND ($5::timestamptz IS NULL OR started_at >= $5) AND ($6::timestamptz IS NULL OR started_at <= $6)`,
		account, f.ActorID, f.TaskID, append([]string{}, f.Statuses...), f.After, f.Before)
}

// Storages lists the account's own storages. Unnamed ones are left out unless
// asked for, as Apify does.
func (t *Tenants) Storages(ctx context.Context, account, kind string, unnamed bool, p Page) ([]json.RawMessage, int, error) {
	return t.list(ctx, "created_at", p, `FROM resources WHERE account_id = $1 AND kind = $2 AND ($3 OR name IS NOT NULL)`, account, kind, unnamed)
}

func (t *Tenants) list(ctx context.Context, order string, p Page, from string, args ...any) ([]json.RawMessage, int, error) {
	var total int
	if err := t.Store.Pool.QueryRow(ctx, "SELECT count(*) "+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	dir := "ASC"
	if p.Desc {
		dir = "DESC"
	}
	sql := fmt.Sprintf("SELECT snapshot %s ORDER BY %s %s, id LIMIT %d OFFSET %d", from, order, dir, p.Limit, p.Offset)
	rows, err := t.Store.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
	return items, total, err
}

// ActorIDs returns the Actors that the account has run.
func (t *Tenants) ActorIDs(ctx context.Context, account string) ([]string, error) {
	rows, err := t.Store.Pool.Query(ctx, "SELECT DISTINCT actor_id FROM runs WHERE account_id = $1 AND apify_run_id IS NOT NULL ORDER BY actor_id", account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// GrantedIDs returns the live grants of one kind.
func (t *Tenants) GrantedIDs(ctx context.Context, account, kind string) ([]string, error) {
	rows, err := t.Store.Pool.Query(ctx, `SELECT DISTINCT resource_id FROM resource_grants WHERE (account_id = $1 OR `+fromPool+`) AND kind = $2
		AND (expires_at IS NULL OR expires_at > now()) ORDER BY resource_id`, account, kind)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
