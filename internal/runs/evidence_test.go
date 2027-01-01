package runs

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

// lists answers the pages of the run list in turn, and the last one again.
func (e *env) lists(pages ...string) {
	n := 0
	e.intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v2/actor-runs" {
			return false
		}
		_, _ = w.Write([]byte(`{"data":` + pages[min(n, len(pages)-1)] + `}`))
		n++
		return true
	})
}

func list(total, offset, count int, ids ...string) string {
	items := make([]string, len(ids))
	for i, id := range ids {
		if items[i] = "null"; id != "null" {
			items[i] = fmt.Sprintf(`{"id":%q,"status":"SUCCEEDED"}`, id)
		}
	}
	return fmt.Sprintf(`{"total":%d,"offset":%d,"limit":2,"count":%d,"desc":false,"items":[%s]}`, total, offset, count, strings.Join(items, ","))
}

// An uncertain start may only be given up when a complete list lacks it.
func TestIncompleteListKeepsTheReservation(t *testing.T) {
	for name, pages := range map[string][]string{
		"total without items":   {list(1, 0, 0)},
		"no total":              {`{"items":[],"count":0,"offset":0}`},
		"no count":              {`{"items":[],"total":0,"offset":0}`},
		"no offset":             {`{"items":[],"total":0,"count":0}`},
		"negative total":        {list(-1, 0, 0)},
		"wrong count":           {list(1, 0, 2, "x1")},
		"wrong offset":          {list(3, 2, 1, "x1")},
		"more items than total": {list(1, 0, 2, "x1", "x2")},
		"null item":             {list(1, 0, 1, "null")},
		"item without id":       {list(1, 0, 1, "")},
		"repeated item":         {list(2, 0, 2, "x1", "x1")},
		"repeated page":         {list(4, 0, 2, "x1", "x2"), list(4, 2, 2, "x1", "x2")},
		"stuck on page one":     {list(4, 0, 2, "x1", "x2")},
		"empty second page":     {list(3, 0, 2, "x1", "x2"), list(3, 2, 0)},
		"shrinking":             {list(4, 0, 2, "x1", "x2"), list(3, 2, 1, "x3")},
		"listed but unreadable": {list(1, 0, 1, "gone")},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.account("Alpha", 50)
			e.begin(a)
			e.age(30 * time.Minute)
			e.exec("INSERT INTO unattributed_runs (apify_run_id, actor_id) VALUES ('x1', 'a'), ('x2', 'a'), ('x3', 'a'), ('', 'a')")
			before := e.text("SELECT covered_until::text FROM reconcile_cursor")
			e.listPage = 2
			e.lists(pages...)
			if err := e.Reconcile(e.ctx); err == nil {
				t.Error("accepted as a complete list")
			}
			if s := e.text("SELECT state FROM runs"); s != StateUncertain || e.spend(a.AccountID) != 5_000_000 {
				t.Errorf("freed without evidence: %s", s)
			}
			if after := e.text("SELECT covered_until::text FROM reconcile_cursor"); after != before {
				t.Error("the cursor moved past runs that were not read")
			}
			e.intercept(nil)
			e.reconcile()
			if s := e.text("SELECT state FROM runs"); s != StateStartFailed || e.spend(a.AccountID) != 0 {
				t.Errorf("a complete list did not settle it: %s", s)
			}
		})
	}
}

func TestCompleteListFreesTheReservation(t *testing.T) {
	for name, pages := range map[string][]string{
		"empty":                    {list(0, 0, 0)},
		"one page":                 {list(1, 0, 1, "x1")},
		"exactly full":             {list(2, 0, 2, "x1", "x2")},
		"two pages":                {list(3, 0, 2, "x1", "x2"), list(3, 2, 1, "x3")},
		"growing while it is read": {list(2, 0, 1, "x1"), list(3, 1, 2, "x2", "x3")},
		"pages smaller than asked": {list(3, 0, 1, "x1"), list(3, 1, 1, "x2"), list(3, 2, 1, "x3")},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.account("Alpha", 50)
			e.begin(a)
			e.age(30 * time.Minute)
			e.exec("INSERT INTO unattributed_runs (apify_run_id, actor_id) VALUES ('x1', 'a'), ('x2', 'a'), ('x3', 'a')")
			e.listPage = 2
			e.lists(pages...)
			e.reconcile()
			if s := e.text("SELECT state FROM runs"); s != StateStartFailed || e.spend(a.AccountID) != 0 {
				t.Errorf("state %s", s)
			}
		})
	}
}

// --- Limits while runs are running ---

func (e *env) running() {
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
}

func (e *env) upstreamStatus(id string) string {
	for _, r := range e.fake.Runs() {
		if r.ID == id {
			return r.Status
		}
	}
	return "gone"
}
