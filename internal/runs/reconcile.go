package runs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/store"
)

const (
	// startGrace is longer than any start request can take.
	startGrace = 5 * time.Minute
	// absentAfter is how old an uncertain start must be before its absence
	// from a complete list proves that it never ran.
	absentAfter = 10 * time.Minute
	// listSlack covers clock differences and slow listings.
	listSlack       = 10 * time.Minute
	defaultListPage = 1000
	maxListPages    = 1000
)

// Reconcile compares the runs in the shared Apify account with the database.
// It finds runs whose start was not confirmed, runs started by other runs, and
// runs that nobody started through the proxy.
func (s *Service) Reconcile(ctx context.Context) error {
	err := s.Store.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `WITH stale AS (UPDATE runs SET state = 'uncertain', last_error = 'the proxy stopped during the start'
				WHERE state = 'starting' AND created_at < now() - make_interval(secs => $1) RETURNING id)
			UPDATE cache_entries SET state = 'dead' WHERE run_id IN (SELECT id FROM stale)`, startGrace.Seconds())
		return err
	})
	if err != nil {
		return err
	}
	var began, since time.Time
	err = s.Store.Pool.QueryRow(ctx, `SELECT now(), least(
			(SELECT covered_until FROM reconcile_cursor),
			(SELECT min(created_at) FROM runs WHERE state = 'uncertain')) - make_interval(secs => $1)`, listSlack.Seconds()).Scan(&began, &since)
	if err != nil {
		return err
	}
	if err := s.scan(ctx, since); err != nil {
		return err
	}
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		// This comes first, because accounts are locked before their runs.
		if err := adoptChildren(ctx, tx); err != nil {
			return err
		}
		// A complete list without the run means that it never started.
		if _, err := tx.Exec(ctx, `UPDATE runs SET state = 'start_failed', last_error = 'Apify has no such run'
			WHERE state = 'uncertain' AND created_at < $1`, began.Add(-absentAfter)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE reconcile_cursor SET covered_until = greatest(covered_until, $1)", began)
		return err
	})
}

// scan reads the whole upstream list since a moment, oldest first, so that
// parents come before the runs they started. A run that is missing from it can
// free a reservation, so a list with anything odd in it is an error.
func (s *Service) scan(ctx context.Context, since time.Time) error {
	var errs []error
	incomplete := func() error { return errors.Join(errIncomplete, errors.Join(errs...)) }
	seen := map[string]bool{}
	total := 0
	for range maxListPages {
		offset := len(seen)
		list, err := s.list(ctx, since, offset, false)
		if err != nil {
			return err
		}
		if list.Items == nil || *list.Items == nil || list.Count == nil || list.Offset == nil || list.Total == nil {
			return incomplete()
		}
		items := *list.Items
		// New runs join at the end. A shrinking list moves runs across the page
		// border, where they would be missed.
		if *list.Count != len(items) || *list.Offset != offset || *list.Total < total || *list.Total < offset+len(items) {
			return incomplete()
		}
		total = *list.Total
		ids := make([]string, len(items))
		for i, r := range items {
			if r.ID == "" || seen[r.ID] {
				return incomplete()
			}
			ids[i], seen[r.ID] = r.ID, true
		}
		unknown, err := s.unknown(ctx, ids)
		if err != nil {
			return err
		}
		for _, id := range unknown {
			// One unreadable run must not hide the others.
			if err := s.identify(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("run %s: %w", id, err))
			}
		}
		if len(seen) == total {
			return errors.Join(errs...)
		}
		if len(items) == 0 {
			break
		}
	}
	return incomplete()
}

// runList is a page of the upstream list. Nil means that a field is missing.
type runList struct {
	Items  *[]apify.Run `json:"items"`
	Count  *int         `json:"count"`
	Offset *int         `json:"offset"`
	Total  *int         `json:"total"`
}

// list reads one page of the upstream runs since a moment.
func (s *Service) list(ctx context.Context, since time.Time, offset int, newestFirst bool) (runList, error) {
	limit := s.listPage
	if limit == 0 {
		limit = defaultListPage
	}
	q := url.Values{"startedAfter": {since.UTC().Format("2006-01-02T15:04:05.000Z")}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
	if newestFirst {
		q.Set("desc", "1")
	}
	var list runList
	err := s.Client.JSON(ctx, http.MethodGet, "/v2/actor-runs", q, &list)
	return list, err
}

// unknown returns those of some upstream runs that were never looked at.
func (s *Service) unknown(ctx context.Context, ids []string) ([]string, error) {
	rows, err := s.Store.Pool.Query(ctx, `SELECT id FROM unnest($1::text[]) WITH ORDINALITY AS t(id, n)
		WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.apify_run_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM unattributed_runs u WHERE u.apify_run_id = t.id) ORDER BY n`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// identify finds out who pays for an unknown upstream run.
func (s *Service) identify(ctx context.Context, id string) error {
	// The list leaves out the client details that identify a run.
	run, err := s.Client.Run(ctx, id, 0)
	if err != nil {
		// Even a 404 says nothing about a run that was just listed.
		return err
	}
	if token := startToken(run.Meta.UserAgent); token != "" {
		var row string
		err := s.Store.Pool.QueryRow(ctx, "SELECT id FROM runs WHERE start_token = $1", token).Scan(&row)
		if err == nil {
			err = s.attach(ctx, row, run)
		}
		// A conflict means that someone reused the token of another run, so it
		// says nothing about this one.
		if !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		var cost *int64
		if n, err := run.CostMicros(); err == nil {
			cost = &n
		}
		s.Log.Warn("found a run that was not started through the proxy", "apify_run", id, "parent", run.Meta.ActorRunID)
		_, err := tx.Exec(ctx, `INSERT INTO unattributed_runs (apify_run_id, actor_id, parent_run_id, started_at, cost_micros)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, id, run.ActID, run.Meta.ActorRunID, run.StartedAt, cost)
		if err != nil {
			return err
		}
		return adoptChildren(ctx, tx)
	})
}

// startToken returns the last token in a User-Agent. Anything before it came
// from the client.
func startToken(agent string) string {
	i := strings.LastIndex(agent, TokenMarker)
	if i < 0 {
		return ""
	}
	return agent[i+len(TokenMarker):]
}

const insertAdopted = `INSERT INTO runs (account_id, api_key_id, apify_run_id, actor_id, parent_run_id, state, started_at, observed_micros, check_at, payer_org_id)
	SELECT account_id, api_key_id, apify_run_id, actor_id, nullif(parent_run_id, ''), 'running', started_at, coalesce(cost_micros, 0), now(), payer_org_id FROM adopted
	ON CONFLICT (apify_run_id) DO NOTHING`

// lockAdoption makes adoptions wait for each other. They would otherwise lock
// the same runs in a different order, or miss a parent that another one is
// adopting. It comes before the lock on an account.
func lockAdoption(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('adopt child runs', 0))")
	return err
}

// adoptChildren gives open runs to the account that owns their parent run,
// level by level.
func adoptChildren(ctx context.Context, tx pgx.Tx) error {
	if err := lockAdoption(ctx, tx); err != nil {
		return err
	}
	// Starts that check a budget see all of the new runs or wait for them, and
	// the organization of the parent must not change in between.
	tag, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id IN (SELECT coalesce(a.pool_id, a.id) FROM unattributed_runs u
			JOIN runs r ON r.apify_run_id = u.parent_run_id JOIN accounts a ON a.id = r.account_id WHERE u.resolved_at IS NULL AND u.parent_run_id <> '')
		ORDER BY id FOR NO KEY UPDATE`)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	for {
		tag, err := tx.Exec(ctx, `WITH adopted AS (
			UPDATE unattributed_runs u SET resolved_at = now(), resolution = 'assigned' FROM runs r
			WHERE u.resolved_at IS NULL AND u.parent_run_id <> '' AND r.apify_run_id = u.parent_run_id
			RETURNING r.account_id, r.api_key_id, u.apify_run_id, u.actor_id, u.parent_run_id, u.started_at, u.cost_micros, r.payer_org_id) `+insertAdopted)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
	}
}

// Assign bills an unattributed run, and the runs it started, to an account.
func (s *Service) Assign(ctx context.Context, apifyRunID, account string) error {
	return s.Store.InTx(ctx, func(tx pgx.Tx) error {
		if err := lockAdoption(ctx, tx); err != nil {
			return err
		}
		// The organization must not change in between.
		if _, err := store.LockAccount(ctx, tx, account); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `WITH adopted AS (
			UPDATE unattributed_runs u SET resolved_at = now(), resolution = 'assigned' FROM accounts a
			WHERE u.resolved_at IS NULL AND u.apify_run_id = $1 AND a.id = $2
			RETURNING a.id AS account_id, NULL::uuid AS api_key_id, u.apify_run_id, u.actor_id, u.parent_run_id, u.started_at, u.cost_micros, coalesce(a.hcb_org_id, '') AS payer_org_id) `+insertAdopted,
			apifyRunID, account)
		if err != nil {
			return store.Translate(err)
		}
		if tag.RowsAffected() == 0 {
			return store.ErrNotFound
		}
		return adoptChildren(ctx, tx)
	})
}

// Dismiss leaves an unattributed run with the shared account.
func (s *Service) Dismiss(ctx context.Context, apifyRunID string) error {
	tag, err := s.Store.Pool.Exec(ctx, "UPDATE unattributed_runs SET resolved_at = now(), resolution = 'dismissed' WHERE apify_run_id = $1 AND resolved_at IS NULL", apifyRunID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}
