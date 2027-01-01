package runs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/store"
)

const (
	// childPages and childReads bound the upstream requests of one look for
	// child runs. What does not fit waits for the next one or for Reconcile.
	childPages = 5
	childReads = 500
	// childTime bounds its duration, since the run checks wait for it.
	childTime = 30 * time.Second
	// endSlack is how long after the end of a run the list may still lack a run
	// that it started. It also covers clock differences.
	endSlack = time.Minute
	// slowStart is the age at which a start without an answer may have become a
	// run that starts others.
	slowStart = time.Minute
)

// findChildren looks for runs that open runs have started, and gives them to
// the owner of their parent. It does so once per PollEvery for all processes
// together, and only while runs are open or have just ended. A run that ended
// counts until a complete look began endSlack after its end, so that a child
// which started just before is found too.
func (s *Service) findChildren(ctx context.Context) error {
	var began, since time.Time
	err := s.Store.Pool.QueryRow(ctx, `UPDATE child_scan c SET next_at = now() + make_interval(secs => $1) FROM reconcile_cursor r
		WHERE c.next_at <= now() AND (
			EXISTS (SELECT 1 FROM runs WHERE state IN ('running', 'uncertain') OR (state = 'starting' AND created_at < now() - make_interval(secs => $2)))
			OR EXISTS (SELECT 1 FROM runs WHERE finished_at > greatest(c.covered_until, r.covered_until) - make_interval(secs => $3)))
		RETURNING now(), greatest(c.covered_until, r.covered_until) - make_interval(secs => $4)`,
		s.PollEvery.Seconds(), slowStart.Seconds(), endSlack.Seconds(), listSlack.Seconds()).Scan(&began, &since)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	lookErr := s.look(ctx, since)
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		// The parent of a run that was seen earlier may be known by now.
		if err := adoptChildren(ctx, tx); err != nil || lookErr != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE child_scan SET covered_until = greatest(covered_until, $1)", began)
		return err
	})
	return errors.Join(lookErr, err)
}

// look identifies the unknown upstream runs since a moment, newest first. What
// an incomplete list does show still counts. Nil means that no run was missed.
func (s *Service) look(ctx context.Context, since time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, childTime)
	defer cancel()
	ids, listErr := s.recent(ctx, since)
	unknown, err := s.unknown(ctx, ids)
	if err != nil {
		return errors.Join(listErr, err)
	}
	errs := []error{listErr}
	if len(unknown) > childReads {
		errs = append(errs, fmt.Errorf("%d new runs wait for the next look", len(unknown)-childReads))
		unknown = unknown[:childReads]
	}
	var mu sync.Mutex
	each(unknown, func(id string) {
		if err := s.identify(ctx, id); err != nil {
			mu.Lock()
			defer mu.Unlock()
			errs = append(errs, fmt.Errorf("run %s: %w", id, err))
		}
	})
	return errors.Join(errs...)
}

// recent lists the upstream runs since a moment, newest first, so that a list
// that is too long loses the old ones. It returns what it has read even with an
// error, which means that runs may be missing.
func (s *Service) recent(ctx context.Context, since time.Time) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	read, total, first, odd := 0, 0, 0, false
	for page := range childPages {
		list, err := s.list(ctx, since, read, true)
		if err != nil {
			return ids, err
		}
		if list.Items == nil || list.Count == nil || list.Offset == nil || list.Total == nil {
			odd = true
		} else {
			odd = odd || *list.Count != len(*list.Items) || *list.Offset != read || *list.Total < total || *list.Total < read+len(*list.Items)
			total = *list.Total
		}
		if page == 0 {
			first = total
		}
		if list.Items == nil || len(*list.Items) == 0 {
			break
		}
		for _, r := range *list.Items {
			if r.ID == "" {
				odd = true
			} else if !seen[r.ID] {
				// New runs push others to the next page, so some come twice.
				seen[r.ID] = true
				ids = append(ids, r.ID)
			}
		}
		if read += len(*list.Items); read >= total {
			break
		}
	}
	if odd || read < total || len(ids) < first {
		return ids, errIncomplete
	}
	return ids, nil
}

// each calls f for every item, a few at a time.
func each(items []string, f func(string)) {
	work := make(chan string)
	var wg sync.WaitGroup
	for range min(checkWorkers, len(items)) {
		wg.Go(func() {
			for x := range work {
				f(x)
			}
		})
	}
	for _, x := range items {
		work <- x
	}
	close(work)
	wg.Wait()
}

// runLeft returns what the limit per run leaves for the run row. Runs that
// another run started share the limit of that run, whatever their depth. One
// that was restarted got a limit of its own. Like the month, the limit begins
// again when its run is restarted, so runs that were counted before do not use
// it up. It reports false when nothing above the run has a limit.
func runLeft(ctx context.Context, db store.DB, row string) (int64, bool, error) {
	var left int64
	// UNION drops repeated rows, so a circle of parents ends.
	err := db.QueryRow(ctx, `WITH RECURSIVE up AS (
			SELECT id, parent_run_id, reserved_micros FROM runs WHERE id = $1
			UNION SELECT p.id, p.parent_run_id, p.reserved_micros FROM up JOIN runs p ON p.apify_run_id = up.parent_run_id WHERE up.reserved_micros = 0
		), down AS (
			SELECT r.id, r.apify_run_id FROM runs r JOIN up ON up.id = r.id WHERE r.reserved_micros > 0
			UNION SELECT c.id, c.apify_run_id FROM down JOIN runs c ON c.parent_run_id = down.apify_run_id WHERE c.reserved_micros = 0
		), top AS (SELECT r.id, coalesce(r.limit_micros, r.reserved_micros) AS limit_now, r.counted_at FROM runs r JOIN up ON up.id = r.id WHERE r.reserved_micros > 0)
		SELECT limit_now - (SELECT coalesce(sum(`+Known+`), 0)::bigint FROM runs
			WHERE id IN (SELECT id FROM down) AND id <> $1 AND (id = top.id OR counted_at >= top.counted_at)) FROM top`, row).Scan(&left)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return left, err == nil, err
}
