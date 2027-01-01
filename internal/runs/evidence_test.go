package runs

import (
	"errors"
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

func (e *env) checkAt(id string) string {
	e.t.Helper()
	return e.text("SELECT coalesce(check_at::text, 'never') FROM runs WHERE apify_run_id = $1", id)
}

func TestPollingDoesNotDeferTheLimitCheck(t *testing.T) {
	for name, poll := range map[string]func(e *env, a Spec, id string) error{
		"run read": func(e *env, _ Spec, id string) error { return e.observeNow(id) },
		"run list": func(e *env, a Spec, _ string) error { return e.Refresh(e.ctx, a.AccountID) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.account("Alpha", 50)
			e.running()
			id := e.start(a)
			e.fake.SetCost(id, "6")
			before := e.checkAt(id)
			for range 3 {
				e.must(poll(e, a, id))
			}
			if got := e.checkAt(id); got != before {
				t.Errorf("the check moved from %s to %s", before, got)
			}
			e.age(31 * time.Second)
			e.must(poll(e, a, id))
			e.check()
			if s := e.status(); s != "ABORTED" {
				t.Errorf("a polled run over its limit is %s", s)
			}
		})
	}
}

func TestPollingDoesNotDeferAMissingCost(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "missing"} }
	id := e.start(a)
	e.age(72 * time.Hour)
	e.check()
	before := e.checkAt(id)
	e.must(e.observeNow(id))
	if got := e.checkAt(id); got != before {
		t.Errorf("the check moved from %s to %s", before, got)
	}
	e.age(9 * time.Minute)
	before = e.checkAt(id)
	e.check()
	if got := e.checkAt(id); got != before {
		t.Error("the worker does not wait between tries")
	}
}

func TestChecksStillMoveWhenTheyShould(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.running()
	id := e.start(a)
	e.age(31 * time.Second)
	due := e.checkAt(id)
	e.check()
	if got := e.checkAt(id); got <= due {
		t.Error("the worker did not plan the next check")
	}
	if n := e.num("SELECT count(*) FROM runs WHERE check_at BETWEEN now() + interval '20 seconds' AND now() + interval '31 seconds'"); n != 1 {
		t.Errorf("next check at %s", e.checkAt(id))
	}
	e.fake.Finish(id, "SUCCEEDED", "0.2")
	e.must(e.observeNow(id))
	if n := e.num("SELECT count(*) FROM runs WHERE check_at < now() + interval '11 seconds'"); n != 1 {
		t.Error("a seen end does not bring the bill forward")
	}
	e.age(11 * time.Second)
	e.must(e.observeNow(id))
	if e.ledger(a.AccountID) != 200_000 || e.num("SELECT count(*) FROM runs WHERE check_at > now() + interval '50 minutes'") != 1 {
		t.Errorf("a read that billed the run did not plan the next stage: %s", e.checkAt(id))
	}
}

func TestRunningChildrenCountAgainstTheBudget(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	parent := e.start(a)
	one, two := e.fake.StartRunning("actPublic2", parent), e.fake.StartRunning("actPublic2", parent)
	e.fake.SetCost(one, "30")
	e.fake.SetCost(two, "30")
	e.reconcile()
	if got := e.spend(a.AccountID); got < 60_000_000 {
		t.Errorf("spend %d right after both were found", got)
	}
	e.check()
	if got := e.spend(a.AccountID); got < 60_000_000 {
		t.Errorf("spend %d after both were checked", got)
	}
	if _, err := e.Begin(e.ctx, a); !errors.Is(err, ErrOverLimit) {
		t.Errorf("another paid start: %v", err)
	}
	if got := e.ledger(a.AccountID); got != 0 {
		t.Errorf("billed %d before anything ended", got)
	}
	e.age(31 * time.Second)
	e.check()
	if s := e.upstreamStatus(one) + e.upstreamStatus(two); s != "ABORTEDABORTED" {
		t.Errorf("children over the limit: %s", s)
	}
	// The final cost replaces the exposure, even when it is lower.
	e.fake.SetCost(one, "1")
	e.fake.SetCost(two, "2")
	e.age(48 * time.Hour)
	e.check()
	if s, l := e.spend(a.AccountID), e.ledger(a.AccountID); s != 3_010_000 || l != 3_010_000 {
		t.Errorf("spend %d, ledger %d", s, l)
	}
	e.begin(a)
}

func TestExposureOfOpenRuns(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.running()
	id := e.start(a)
	e.fake.SetCost(id, "1")
	e.must(e.observeNow(id))
	if got := e.spend(a.AccountID); got != 5_000_000 {
		t.Errorf("cost and reservation were added up: %d", got)
	}
	old, err := e.Client.Run(e.ctx, id, 0)
	old = need(t, old, err)
	e.fake.SetCost(id, "7.5")
	e.must(e.observeNow(id))
	if got := e.spend(a.AccountID); got != 7_500_000 {
		t.Errorf("a run over its reservation holds %d", got)
	}
	e.must(e.Observe(e.ctx, old))
	if got := e.spend(a.AccountID); got != 7_500_000 {
		t.Errorf("an old copy lowered the exposure to %d", got)
	}
	e.fake.SetCost(id, "missing")
	e.must(e.observeNow(id))
	if got := e.spend(a.AccountID); got != 7_500_000 {
		t.Errorf("a missing cost counts as %d", got)
	}
	if e.num("SELECT count(*) FROM ledger_entries") != 0 {
		t.Error("exposure was billed")
	}
}

func TestAssignedRunCountsWhileItRuns(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	id := e.fake.StartRunning("actPublic2", "")
	e.fake.SetCost(id, "49")
	e.reconcile()
	e.must(e.Assign(e.ctx, id, a.AccountID))
	if got := e.spend(a.AccountID); got != 49_000_000 {
		t.Errorf("spend %d", got)
	}
	if p := e.begin(a); p.MaxMicros != 1_000_000 {
		t.Errorf("limit %d", p.MaxMicros)
	}
	e.age(time.Minute)
	e.check()
	if s := e.upstreamStatus(id); s != "RUNNING" {
		t.Errorf("a run that the account did not start was stopped: %s", s)
	}
}

func TestResurrectKeepsTheObservedCost(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.running()
	id := e.start(a)
	e.fake.Finish(id, "SUCCEEDED", "3")
	e.must(e.observeNow(id)) // too early to bill
	limit, err := e.Resurrect(e.ctx, id, "", 5_000_000, 0)
	if err != nil || limit != 8_000_000 {
		t.Errorf("limit %d, %v; want the cost so far plus 5", limit, err)
	}
}

func TestMissingEndStillSettles(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.HideEnd = true
	id := e.start(a)
	e.must(e.observeNow(id))
	end := e.text("SELECT finished_at::text FROM runs")
	for range 3 {
		e.must(e.observeNow(id))
	}
	if got := e.text("SELECT finished_at::text FROM runs"); got != end {
		t.Errorf("the end moved from %s to %s", end, got)
	}
	e.age(11 * time.Second)
	e.must(e.observeNow(id))
	e.check()
	if got := e.ledger(a.AccountID); got != 10_000 {
		t.Fatalf("billed %d after the first stage", got)
	}
	e.age(time.Hour)
	e.check()
	e.age(24 * time.Hour)
	e.check()
	if ok, _ := e.Settled(e.ctx, id); !ok {
		t.Errorf("never settled; next check %s", e.checkAt(id))
	}
	// An end that Apify reports later is the better one.
	e.fake.HideEnd = false
	e.must(e.observeNow(id))
	if got := e.text("SELECT finished_at::text FROM runs"); got == end {
		t.Error("the real end was ignored")
	}
}

func TestMissingEndCountsPerExecution(t *testing.T) {
	for name, again := range map[string]func(e *env, id string) error{
		"reboot":    func(e *env, id string) error { return e.Reopen(e.ctx, id, "", 5_000_000) },
		"metamorph": func(e *env, id string) error { return e.Reopen(e.ctx, id, "", 5_000_000) },
		"resurrect": func(e *env, id string) error { _, err := e.Resurrect(e.ctx, id, "", 5_000_000, 0); return err },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.account("Alpha", 50)
			e.fake.HideEnd = true
			id := e.start(a)
			e.must(e.observeNow(id))
			e.age(30 * time.Hour)
			e.check()
			if ok, _ := e.Settled(e.ctx, id); !ok {
				t.Fatal("the first execution did not settle")
			}
			e.must(again(e, id))
			resp, err := e.Client.Exchange(e.ctx, "POST", "/v2/actor-runs/"+id+"/"+name, nil, nil, nil)
			if err != nil || resp == nil || resp.Status != 200 {
				t.Fatal(err)
			}
			e.age(40 * time.Hour) // it runs for long
			e.must(e.observeNow(id))
			e.fake.Finish(id, "SUCCEEDED", "0.5")
			e.must(e.observeNow(id))
			if ok, _ := e.Settled(e.ctx, id); ok {
				t.Error("the second execution settled with the end of the first")
			}
			if n := e.num("SELECT count(*) FROM runs WHERE finished_at > now() - interval '1 minute'"); n != 1 {
				t.Errorf("end %s", e.text("SELECT finished_at::text FROM runs"))
			}
			e.age(11 * time.Second)
			e.check()
			if got := e.ledger(a.AccountID); got != 500_000 {
				t.Errorf("billed %d", got)
			}
			e.age(25 * time.Hour)
			e.check()
			if ok, _ := e.Settled(e.ctx, id); !ok {
				t.Error("the second execution never settled")
			}
		})
	}
}
