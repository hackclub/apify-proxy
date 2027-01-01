package cache

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/policy"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

const (
	// minGrant keeps a shared result readable long enough to page through it.
	minGrant = 24 * time.Hour
	// startWait is how long a follower waits for the leader's run to exist.
	startWait = 100 * time.Second
	// startStale is the age at which a start without an answer is given up.
	startStale = 2 * time.Minute
	// sampleItems is how many dataset items decide if a result is useful.
	sampleItems = "5"
)

// Cache looks up shared results.
type Cache struct {
	Store  *store.Store
	Client *apify.Client
	Runs   *runs.Service
}

// Hit is a run that answers a request. It may still be running.
type Hit struct {
	entry    string
	row      string
	version  int64
	Run      *apify.Run
	Response *apify.Response
}

// ErrStale reports a hit whose run changed after it was found.
var ErrStale = errors.New("the shared run has changed")

// Find returns a hit that is at most ttl old, or nil. It asks upstream every
// time, because the run or its dataset may have been deleted since.
// An error means that the cache cannot be used now; the entry stays.
func (c *Cache) Find(ctx context.Context, key []byte, ttl time.Duration) (*Hit, error) {
	giveUp := time.Now().Add(startWait)
	// The newest entry wins, so that a refresh takes effect. While it is still
	// in flight, an older finished result is the better answer.
	onlyReady := false
	var inFlight *Hit
	for {
		var entry, row, entryState, runState string
		var runID *string
		var stale bool
		var version int64
		err := c.Store.Pool.QueryRow(ctx, `SELECT e.id, e.state, r.id, r.state, r.apify_run_id, r.created_at < now() - make_interval(secs => $3), r.result_version
			FROM cache_entries e JOIN runs r ON r.id = e.run_id
			WHERE e.key = $1 AND ((e.state = 'pending' AND NOT $4) OR (e.state = 'ready' AND r.finished_at > now() - make_interval(secs => $2)))
			ORDER BY e.created_at DESC LIMIT 1`, key, ttl.Seconds(), startStale.Seconds(), onlyReady).
			Scan(&entry, &entryState, &row, &runState, &runID, &stale, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			if !onlyReady || inFlight != nil {
				return inFlight, nil
			}
			if time.Now().After(giveUp) {
				return nil, errors.New("timed out waiting for another start")
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			onlyReady = false
			continue
		}
		if err != nil {
			return nil, err
		}
		if runID == nil {
			if stale || runState != runs.StateStarting {
				if err := c.set(ctx, entry, "dead"); err != nil {
					return nil, err
				}
				continue
			}
			onlyReady = true
			continue
		}
		hit, err := c.check(ctx, *runID)
		if err != nil {
			return nil, err
		}
		if hit == nil {
			if err := c.set(ctx, entry, "dead"); err != nil {
				return nil, err
			}
			continue
		}
		hit.entry, hit.row, hit.version = entry, row, version
		if !hit.Run.Terminal() {
			onlyReady, inFlight = true, hit
			continue
		}
		if entryState == "pending" {
			// Its age counts from the end of the run, so look again.
			if err := c.set(ctx, entry, "ready"); err != nil {
				return nil, err
			}
			continue
		}
		return hit, nil
	}
}

// Recheck reads the run of a hit again after a wait. It returns nil when the
// run ended without a result that others can use.
func (c *Cache) Recheck(ctx context.Context, old *Hit) (*Hit, error) {
	hit, err := c.check(ctx, old.Run.ID)
	if err != nil {
		return nil, err
	}
	if hit == nil {
		return nil, c.set(ctx, old.entry, "dead")
	}
	hit.entry, hit.row, hit.version = old.entry, old.row, old.version
	return hit, nil
}

// set changes the state of a live entry. A dead entry stays dead.
func (c *Cache) set(ctx context.Context, entry, state string) error {
	_, err := c.Store.Pool.Exec(ctx, "UPDATE cache_entries SET state = $2 WHERE id = $1 AND state <> 'dead'", entry, state)
	return err
}

// check returns nil when the run cannot answer other requests.
func (c *Cache) check(ctx context.Context, runID string) (*Hit, error) {
	resp, err := c.Client.Exchange(ctx, http.MethodGet, "/v2/actor-runs/"+url.PathEscape(runID), nil, nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.Status == http.StatusNotFound {
		return nil, nil
	}
	if resp.Status != http.StatusOK {
		return nil, &apify.Error{Response: *resp}
	}
	var run apify.Run
	if err := apify.DecodeData(resp.Body, &run); err != nil {
		return nil, err
	}
	if err := c.Runs.Observe(ctx, &run); err != nil {
		return nil, err
	}
	hit := &Hit{Run: &run, Response: resp}
	if !run.Terminal() {
		return hit, nil
	}
	if run.Status != apify.StatusSucceeded || run.DefaultDatasetID == "" {
		return nil, nil
	}
	items, err := c.Client.Exchange(ctx, http.MethodGet, "/v2/datasets/"+url.PathEscape(run.DefaultDatasetID)+"/items",
		url.Values{"limit": {sampleItems}, "format": {"json"}}, nil, nil)
	if err != nil {
		return nil, err
	}
	if items.Status == http.StatusNotFound {
		return nil, nil
	}
	if items.Status != http.StatusOK {
		return nil, &apify.Error{Response: *items}
	}
	if !useful(items.Body) {
		return nil, nil
	}
	return hit, nil
}

// Use records a served hit and lets the account read the shared run. It fails
// with ErrStale when the run has changed since Find.
func (c *Cache) Use(ctx context.Context, id *store.Identity, hit *Hit, ttl time.Duration) error {
	return c.Store.InTx(ctx, func(tx pgx.Tx) error {
		var owner string
		// The lock makes a change wait, so that it also ends these grants.
		err := tx.QueryRow(ctx, "SELECT account_id FROM runs WHERE id = $1 AND result_version = $2 FOR SHARE", hit.row, hit.version).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		if owner != id.AccountID {
			expires := time.Now().Add(max(ttl, minGrant))
			for _, g := range [][2]string{
				{tenant.GrantRun, hit.Run.ID},
				{policy.Dataset, hit.Run.DefaultDatasetID},
				{policy.KeyValueStore, hit.Run.DefaultKeyValueStoreID},
			} {
				if err := tenant.GrantCached(ctx, tx, id.AccountID, g[0], g[1], hit.row, expires); err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(ctx, "INSERT INTO cache_events (account_id, api_key_id, run_id) VALUES ($1, $2, $3)", id.AccountID, id.KeyID, hit.row)
		return err
	})
}
