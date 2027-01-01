package runs

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
)

// poll is one round of run checks. Reconcile, which runs every 15 minutes, has
// no part in it.
func (e *env) poll() {
	e.t.Helper()
	e.age(31 * time.Second)
	e.check()
}

// children starts running children that each cost the same so far.
func (e *env) children(parent, cost string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = e.fake.StartRunning("actPublic2", parent)
		e.fake.SetCost(ids[i], cost)
	}
	return ids
}

func (e *env) wantStatus(want string, ids ...string) {
	e.t.Helper()
	for _, id := range ids {
		if s := e.upstreamStatus(id); s != want {
			e.t.Errorf("run %s is %s, want %s", id, s, want)
		}
	}
}

func TestChildrenExhaustATokenWithinOnePoll(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 1)
	e.plan("0.1", -1)
	parent := e.start(s)
	e.check()
	children := e.children(parent, "12.5", 2)
	e.poll()
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != KeyExhausted || k.SpentMicros < 25_000_000 {
		t.Errorf("the key is %s and spent %d", k.Status, k.SpentMicros)
	}
	e.wantStatus("ABORTED", children...)
}

// requests counts the lists and the reads of single runs so far.
func (e *env) requests() (lists, reads int) {
	for _, r := range e.fake.Requests() {
		if r.Path == "/v2/actor-runs" {
			lists++
		} else if r.Method == "GET" && strings.HasPrefix(r.Path, "/v2/actor-runs/") {
			reads++
		}
	}
	return lists, reads
}

func (e *env) owner(id string) string {
	e.t.Helper()
	return e.text("SELECT coalesce((SELECT account_id::text FROM runs WHERE apify_run_id = $1), 'nobody')", id)
}

func TestBillOfChildrenStaysWithinTheLimit(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 1)
	e.plan("0.1", -1)
	parent := e.start(s)
	e.children(parent, "12.5", 2)
	e.poll()
	e.fake.Finish(parent, "SUCCEEDED", "0.1")
	e.age(48 * time.Hour)
	e.check()
	if n := e.num("SELECT sum(cost_micros) FROM runs"); n != 25_100_000 {
		t.Errorf("the actual cost became %d", n)
	}
	if n := e.ledger(s.AccountID); n != 1_000_000 {
		t.Errorf("billed %d", n)
	}
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.BilledMicros != 1_000_000 || k.UnbilledMicros != 24_100_000 {
		t.Errorf("%+v", k)
	}
}

func TestChildrenOfChildrenAreStopped(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
	e.plan("0.1", -1)
	ids := []string{e.start(s)}
	for range 3 {
		ids = append(ids, e.children(ids[len(ids)-1], "5", 1)...)
	}
	e.poll()
	e.wantStatus("ABORTED", ids[1:]...)
	for i, id := range ids[1:] {
		if p := e.text("SELECT parent_run_id FROM runs WHERE apify_run_id = $1", id); p != ids[i] {
			t.Errorf("the parent of %s is %s", id, p)
		}
	}
	if n := e.num("SELECT count(*) FROM runs WHERE api_key_id = $1", s.KeyID); n != 4 {
		t.Errorf("%d runs count against the key", n)
	}
}

func TestChildOfARunThatJustEnded(t *testing.T) {
	for name, hidden := range map[string]bool{"listed at once": false, "listed late": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
			e.running()
			parent := e.start(s)
			e.check()
			child := e.children(parent, "12.5", 1)
			e.fake.Finish(parent, "SUCCEEDED", "0.1")
			// The proxy learns of the end before it looks for children.
			e.must(e.observeNow(parent))
			if hidden {
				e.lists(list(0, 0, 0))
				e.poll()
				e.intercept(nil)
			}
			e.poll()
			e.wantStatus("ABORTED", child...)
			// The child has ended too. The looks stop soon after.
			for range 5 {
				e.poll()
			}
			before, _ := e.requests()
			for range 5 {
				e.poll()
			}
			if after, _ := e.requests(); after != before {
				t.Errorf("%d lists without open runs", after-before)
			}
		})
	}
}

// The service was down when the parent started a child and ended.
func TestChildIsFoundAfterARestart(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
	e.running()
	parent := e.start(s)
	e.check()
	child := e.children(parent, "12.5", 1)
	e.fake.Finish(parent, "SUCCEEDED", "0.1")
	e.age(3 * time.Hour)
	old := e.Service
	e.Service = &Service{Store: old.Store, Client: old.Client, Log: old.Log, RunMaxMicros: old.RunMaxMicros, SettleDelays: old.SettleDelays, PollEvery: old.PollEvery}
	e.check()
	e.wantStatus("ABORTED", child...)
}

func TestLooksForChildrenAreBounded(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	for range 3 {
		e.poll()
	}
	if n, _ := e.requests(); n != 0 {
		t.Errorf("%d lists without any run", n)
	}
	e.running()
	for range 5 {
		e.start(a)
	}
	stranger := e.fake.StartRunning("actPublic2", "")
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			for range 3 {
				if _, err := e.CheckDue(e.ctx); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if lists, reads := e.requests(); lists != 1 || reads != 1 {
		t.Errorf("%d lists and %d reads, want one of each", lists, reads)
	}
	e.poll()
	e.poll()
	// Later looks do not read the runs again that they know. The 10 are checks.
	if lists, reads := e.requests(); lists != 3 || reads != 11 {
		t.Errorf("%d lists and %d reads after two more polls", lists, reads)
	}
	e.wantStatus("RUNNING", stranger)
	if got := e.owner(stranger); got != "nobody" {
		t.Errorf("a stranger's run belongs to %s", got)
	}
}

func TestTooLongListStillShowsTheNewestChildren(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
	e.running()
	parent := e.start(s)
	for range 12 {
		e.fake.Start("actPublic2", "", "0.1")
	}
	child := e.children(parent, "12.5", 1)
	e.listPage = 2
	before := e.text("SELECT covered_until::text FROM child_scan")
	e.check()
	e.wantStatus("ABORTED", child...)
	if n, _ := e.requests(); n != childPages {
		t.Errorf("%d lists", n)
	}
	if after := e.text("SELECT covered_until::text FROM child_scan"); after != before {
		t.Error("the cursor moved past runs that were not listed")
	}
}

func TestReadsOfNewRunsAreBounded(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.running()
	e.start(a)
	for range childReads + 20 {
		e.fake.Start("actPublic2", "", "0.1")
	}
	e.check()
	if _, reads := e.requests(); reads != childReads {
		t.Errorf("%d reads", reads)
	}
	e.age(31 * time.Second)
	e.check()
	if n := e.num("SELECT count(*) FROM unattributed_runs"); n != childReads+20 {
		t.Errorf("%d found in the end", n)
	}
}

// An odd list proves nothing, but the runs in it exist.
func TestOddListFindsChildrenAndFreesNothing(t *testing.T) {
	for name, page := range map[string]func(child string) string{
		"no total":              func(c string) string { return `{"items":[{"id":"` + c + `"}],"count":1,"offset":0}` },
		"no offset":             func(c string) string { return `{"items":[{"id":"` + c + `"}],"count":1,"total":1}` },
		"wrong count":           func(c string) string { return list(1, 0, 2, c) },
		"cut short":             func(c string) string { return list(40, 0, 1, c) },
		"item without id":       func(c string) string { return list(3, 0, 3, "", "null", c) },
		"more items than total": func(c string) string { return list(0, 0, 1, c) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
			e.running()
			parent := e.start(s)
			lost := e.begin(e.account("Beta", 50))
			e.exec("UPDATE runs SET state = 'uncertain', created_at = now() - interval '1 hour' WHERE id = $1", lost.ID)
			child := e.children(parent, "12.5", 1)
			e.lists(page(child[0]))
			before := e.text("SELECT c.covered_until::text || r.covered_until::text FROM child_scan c, reconcile_cursor r")
			e.check()
			e.wantStatus("ABORTED", child...)
			if s := e.text("SELECT state FROM runs WHERE id = $1", lost.ID); s != StateUncertain {
				t.Errorf("freed without evidence: %s", s)
			}
			if after := e.text("SELECT c.covered_until::text || r.covered_until::text FROM child_scan c, reconcile_cursor r"); after != before {
				t.Error("a cursor moved")
			}
		})
	}
}

// Only Reconcile, which lists everything since an uncertain start, may give it up.
func TestLookForChildrenIsNoEvidenceOfAbsence(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.running()
	e.start(a)
	lost := e.begin(a)
	e.exec("UPDATE runs SET state = 'uncertain', created_at = now() - interval '1 hour' WHERE id = $1", lost.ID)
	before := e.text("SELECT covered_until::text FROM reconcile_cursor")
	e.check()
	if s := e.text("SELECT state FROM runs WHERE id = $1", lost.ID); s != StateUncertain || e.spend(a.AccountID) != 10_000_000 {
		t.Errorf("state %s", s)
	}
	if after := e.text("SELECT covered_until::text FROM reconcile_cursor"); after != before {
		t.Error("the cursor of Reconcile moved")
	}
}

func TestLookForChildrenSurvivesTrouble(t *testing.T) {
	for _, what := range []string{"list", "read", "database"} {
		t.Run(what, func(t *testing.T) {
			e := newEnv(t)
			s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
			e.running()
			parent := e.start(s)
			two := e.children(parent, "12.5", 2)
			before := e.text("SELECT covered_until::text FROM child_scan")
			if what == "database" {
				e.exec(`CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''disk full''; END'`)
				e.exec("CREATE TRIGGER broken BEFORE INSERT ON unattributed_runs FOR EACH ROW EXECUTE FUNCTION broken()")
			}
			e.intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if (what == "list" && r.URL.Path == "/v2/actor-runs") || (what == "read" && strings.HasSuffix(r.URL.Path, two[0])) {
					fakeapify.Fail(w, 500, "internal")
					return true
				}
				return false
			})
			e.check()
			if what == "read" {
				e.wantStatus("ABORTED", two[1])
			}
			e.wantStatus("RUNNING", two[0])
			if after := e.text("SELECT covered_until::text FROM child_scan"); after != before {
				t.Error("the cursor moved past a run that was not read")
			}
			e.intercept(nil)
			e.exec("DROP TRIGGER IF EXISTS broken ON unattributed_runs")
			e.poll()
			e.wantStatus("ABORTED", two...)
		})
	}
}

// The child is listed before the proxy knows the upstream ID of its parent.
func TestChildOfAStartWithoutAnAnswer(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
	e.running()
	e.start(e.account("Beta", 50)) // keeps the looks going
	var child string
	e.fake.Change(func() {
		e.fake.AfterStart = func(_ http.ResponseWriter, parent *fakeapify.Run) bool {
			child = e.children(parent.ID, "12.5", 1)[0]
			e.intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, parent.ID) {
					fakeapify.Fail(w, 500, "internal")
					return true
				}
				return false
			})
			e.check()
			if got := e.owner(child); got != "nobody" {
				t.Errorf("adopted by %s without a parent", got)
			}
			return false
		}
	})
	e.start(s)
	e.intercept(nil)
	e.poll()
	if got := e.owner(child); got != s.AccountID {
		t.Errorf("the child belongs to %s", got)
	}
	e.wantStatus("ABORTED", child)
}

func TestChildrenHaveOneOwner(t *testing.T) {
	e := newEnv(t)
	a, b := e.account("Alpha", 1000), e.account("Beta", 1000)
	e.running()
	pa, pb := e.start(a), e.start(b)
	dismissed := e.fake.StartRunning("actPublic2", "")
	e.reconcile()
	e.must(e.Dismiss(e.ctx, dismissed))
	want := map[string]string{dismissed: "nobody"}
	for range 10 {
		for parent, owner := range map[string]string{pa: a.AccountID, pb: b.AccountID, dismissed: "nobody"} {
			child := e.children(parent, "0.01", 1)[0]
			want[child], want[e.children(child, "0.01", 1)[0]] = owner, owner
		}
	}
	e.age(31 * time.Second)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := e.CheckDue(e.ctx); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := e.Reconcile(e.ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for id, owner := range want {
		if got := e.owner(id); got != owner {
			t.Errorf("%s belongs to %s, want %s", id, got, owner)
		}
	}
	// 5 for the parent and a cent for each of its 20 descendants.
	if x, y := e.spend(a.AccountID), e.spend(b.AccountID); x != 5_200_000 || y != 5_200_000 {
		t.Errorf("spend %d and %d", x, y)
	}
	e.wantStatus("RUNNING", dismissed)
}

func TestChildrenCountAgainstTheMonth(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 6)
	e.running()
	parent := e.start(a)
	e.children(parent, "0.9", 1)
	e.poll()
	if _, err := e.Begin(e.ctx, a); err != nil {
		t.Errorf("a cent is left: %v", err)
	}
	over := e.children(parent, "0.2", 1)
	e.poll()
	if _, err := e.Begin(e.ctx, a); !errors.Is(err, ErrOverLimit) {
		t.Errorf("%v", err)
	}
	e.wantStatus("ABORTED", over...)
}

func TestChildrenShareTheLimitOfTheirRun(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.running()
	parent, other := e.start(a), e.start(a)
	e.fake.SetCost(parent, "1")
	child := e.children(parent, "1.9", 1)
	grandchild := e.children(child[0], "2", 1)
	e.poll()
	e.wantStatus("RUNNING", parent, child[0], grandchild[0])
	if err := e.Reopen(e.ctx, parent, a.KeyID); err != nil {
		t.Errorf("reopened with a dime left: %v", err)
	}
	e.fake.SetCost(grandchild[0], "2.2")
	e.poll()
	if err := e.Reopen(e.ctx, parent, a.KeyID); !errors.Is(err, ErrRunLimit) {
		t.Errorf("reopened without anything left: %v", err)
	}
	e.poll()
	e.wantStatus("ABORTED", parent, child[0], grandchild[0])
	e.wantStatus("RUNNING", other)
	// A new start of the run has a new limit, which old children do not use up.
	e.check()
	if limit, err := e.Resurrect(e.ctx, parent, a.KeyID, 0, 0); err != nil || limit != 6_000_000 {
		t.Fatalf("%d, %v", limit, err)
	}
	if _, err := e.Client.Exchange(e.ctx, "POST", "/v2/actor-runs/"+parent+"/resurrect", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.poll()
	e.wantStatus("RUNNING", parent)
	late := e.children(parent, "5.5", 1)
	e.poll()
	e.wantStatus("ABORTED", late...)
}

func TestChildWithoutACostNeedsSomethingLeft(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 1000), 1)
	t2, _ := e.limitedKey(e.account("Beta", 1000), 9)
	e.running()
	stopped := e.children(e.start(s), "missing", 1)
	kept := e.children(e.start(t2), "missing", 1)
	e.poll()
	e.wantStatus("ABORTED", stopped...)
	e.wantStatus("RUNNING", kept...)
}

func TestCircleOfParentsEnds(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.running()
	x := e.start(a)
	y := e.children(x, "1", 1)[0]
	e.poll()
	for _, reserved := range []int{0, 5_000_000} {
		e.exec("UPDATE runs SET parent_run_id = $2, reserved_micros = $3 WHERE apify_run_id = $1", x, y, reserved)
		e.poll()
		e.wantStatus("RUNNING", x, y)
	}
}

// waitForLock returns once somebody waits for a lock in the database.
func (e *env) waitForLock() {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if e.num("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") > 0 {
			return
		}
	}
	e.t.Error("nobody waits for the lock")
}

// An account can get its first organization while a child run is adopted. The
// child must belong to the same one as its parent.
func TestAdoptionWaitsForTheOrganization(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.running()
	child := e.children(e.start(a), "1", 1)[0]
	done := make(chan error, 1)
	e.must(e.Store.InTx(e.ctx, func(tx pgx.Tx) error {
		if _, err := store.LockAccount(e.ctx, tx, a.AccountID); err != nil {
			return err
		}
		go func() { _, err := e.CheckDue(e.ctx); done <- err }()
		e.waitForLock()
		if _, err := tx.Exec(e.ctx, "UPDATE accounts SET hcb_org_id = 'org_example' WHERE id = $1", a.AccountID); err != nil {
			return err
		}
		return e.Attribute(e.ctx, tx, a.AccountID, false, "")
	}))
	e.must(<-done)
	if got := e.text("SELECT payer_org_id FROM runs WHERE apify_run_id = $1", child); got != "org_example" {
		t.Errorf("the child belongs to %q", got)
	}
}

// Two processes find a child and its own child at the same time.
func TestAdoptionsSeeEachOther(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.running()
	child := e.children(e.start(a), "1", 1)[0]
	grandchild := e.children(child, "1", 1)[0]
	done := make(chan error, 1)
	e.must(e.Store.InTx(e.ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `INSERT INTO unattributed_runs (apify_run_id, actor_id, parent_run_id)
			SELECT $1, 'actPublic2', apify_run_id FROM runs`, child)
		if err != nil {
			return err
		}
		if err := adoptChildren(e.ctx, tx); err != nil {
			return err
		}
		go func() { done <- e.identify(e.ctx, grandchild) }()
		e.waitForLock()
		return nil
	}))
	e.must(<-done)
	if got := e.owner(grandchild); got != a.AccountID {
		t.Errorf("the grandchild belongs to %s", got)
	}
}

// Whoever changes an organization locks the account and then its runs. Reconcile
// must not hold a run while it waits for the account.
func TestReconcileLocksAccountsBeforeRuns(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.running()
	parent := e.start(a)
	lost := e.begin(a)
	e.exec("UPDATE runs SET state = 'uncertain', created_at = now() - interval '1 hour' WHERE id = $1", lost.ID)
	// The child was seen before its parent was known, so only the end of
	// Reconcile adopts it.
	e.exec("INSERT INTO unattributed_runs (apify_run_id, actor_id, parent_run_id) VALUES ('runChild', 'actPublic2', $1)", parent)
	done := make(chan error, 1)
	e.must(e.Store.InTx(e.ctx, func(tx pgx.Tx) error {
		if _, err := store.LockAccount(e.ctx, tx, a.AccountID); err != nil {
			return err
		}
		go func() { done <- e.Reconcile(e.ctx) }()
		e.waitForLock()
		return e.Attribute(e.ctx, tx, a.AccountID, false, "")
	}))
	e.must(<-done)
	if got := e.owner("runChild"); got != a.AccountID {
		t.Errorf("the child belongs to %s", got)
	}
	if got := e.text("SELECT state FROM runs WHERE id = $1", lost.ID); got != StateStartFailed {
		t.Errorf("the lost start is %s", got)
	}
}
