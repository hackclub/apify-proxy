package runs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

type env struct {
	*Service
	t    *testing.T
	ctx  context.Context
	fake *fakeapify.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	fake, s := fakeapify.New(t), testdb.New(t)
	c, err := apify.New(fake.URL, fakeapify.Token, "")
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, ctx: context.Background(), fake: fake, Service: &Service{
		Store: s, Client: c, Log: slog.New(slog.DiscardHandler), RunMaxMicros: 5 * money.MicrosPerUSD,
		SettleDelays: []time.Duration{10 * time.Second, time.Hour, 24 * time.Hour}, PollEvery: 30 * time.Second,
		ReserveMicros: money.MicrosPerUSD / 5, MaxOpenPerKey: 25, MaxOpenPerAccount: 100,
	}}
}

// need returns a value that must exist.
func need[T any](t *testing.T, v *T, err error) *T {
	t.Helper()
	if err != nil || v == nil {
		t.Fatalf("%v, %v", v, err)
	}
	return v
}

func (e *env) begin(s Spec) *Pending {
	e.t.Helper()
	p, err := e.Begin(e.ctx, s)
	return need(e.t, p, err)
}

// status returns the upstream status of the only run.
func (e *env) status() string {
	e.t.Helper()
	all := e.fake.Runs()
	if len(all) != 1 {
		e.t.Fatalf("%d runs", len(all))
	}
	return all[0].Status
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.Store.Pool.Exec(e.ctx, sql, args...)
	e.must(err)
}

func (e *env) num(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	e.must(e.Store.Pool.QueryRow(e.ctx, sql, args...).Scan(&n))
	return n
}

func (e *env) text(sql string, args ...any) string {
	e.t.Helper()
	var s string
	e.must(e.Store.Pool.QueryRow(e.ctx, sql, args...).Scan(&s))
	return s
}

func (e *env) account(name string, limitUSD int64) Spec {
	e.t.Helper()
	a, err := e.Store.CreateAccount(e.ctx, store.NewAccount{Name: name, SpendLimitMicros: limitUSD * money.MicrosPerUSD})
	a = need(e.t, a, err)
	k, _, err := e.Store.CreateAPIKey(e.ctx, a.ID, "test", nil)
	return Spec{AccountID: a.ID, KeyID: need(e.t, k, err).ID, ActorID: "actPublic1", MaxMicros: 5 * money.MicrosPerUSD}
}

// start starts a run and returns its upstream ID.
func (e *env) start(s Spec) string {
	e.t.Helper()
	p := e.begin(s)
	run, _, err := e.Launch(e.ctx, p, "/v2/actors/actPublic1/runs", url.Values{}, http.Header{}, []byte("{}"))
	e.must(err)
	if run == nil {
		e.t.Fatal("no run started")
	}
	return run.ID
}

// age moves everything into the past.
func (e *env) age(d time.Duration) {
	e.t.Helper()
	e.fake.Age(d)
	e.exec(`UPDATE runs SET started_at = started_at - $1::interval, finished_at = finished_at - $1::interval,
		created_at = created_at - $1::interval, check_at = check_at - $1::interval, reopened_at = reopened_at - $1::interval`, d)
	e.exec("UPDATE reconcile_cursor SET covered_until = covered_until - $1::interval", d)
	e.exec("UPDATE child_scan SET covered_until = covered_until - $1::interval, next_at = next_at - $1::interval", d)
}

func (e *env) check() {
	e.t.Helper()
	_, err := e.CheckDue(e.ctx)
	e.must(err)
}

func (e *env) reconcile() {
	e.t.Helper()
	e.must(e.Reconcile(e.ctx))
}

func (e *env) ledger(account string) int64 {
	e.t.Helper()
	return e.num("SELECT coalesce(sum(amount_micros), 0)::bigint FROM ledger_entries WHERE account_id = $1", account)
}

func (e *env) spend(account string) int64 {
	e.t.Helper()
	n, err := MonthSpend(e.ctx, e.Store.Pool, account, "")
	e.must(err)
	return n
}

func TestReservationHoldsBudgetUntilTheCostIsKnown(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 7)
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "0.25"} }
	})
	e.start(a)
	if got := e.spend(a.AccountID); got != 5_000_000 {
		t.Errorf("held %d", got)
	}
	e.start(a)
	runs := e.fake.Runs()
	if len(runs) != 2 || runs[0].MaxCharge != "5" || runs[1].MaxCharge != "2" {
		t.Fatalf("charge limits sent upstream: %+v", runs)
	}
	if _, err := e.Begin(e.ctx, a); !errors.Is(err, ErrOverLimit) {
		t.Fatalf("over the limit: %v", err)
	}
	e.age(31 * time.Second)
	e.check() // sees the end of the runs
	e.check() // and their cost
	if got := e.spend(a.AccountID); got != 500_000 {
		t.Errorf("spend %d", got)
	}
	e.start(a)
	e.exec("UPDATE runs SET counted_at = counted_at - interval '32 days'")
	if got := e.spend(a.AccountID); got != 0 {
		t.Errorf("last month still counts: %d", got)
	}
}

func TestConcurrentStartsCannotOverspend(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 12)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var reserved int64
	for range 20 {
		wg.Go(func() {
			p, err := e.Begin(e.ctx, a)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				reserved += p.MaxMicros
			} else if !errors.Is(err, ErrOverLimit) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if reserved != 12_000_000 {
		t.Errorf("reserved %d of 12000000", reserved)
	}
}

func TestSettlementStages(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "0.10"} }
	})
	id := e.start(a)
	e.must(e.observeNow(id))
	if got := e.ledger(a.AccountID); got != 0 {
		t.Errorf("billed %d before the cost settled", got)
	}
	for _, step := range []struct {
		wait    time.Duration
		cost    string
		ledger  int64
		entries int64
		settled bool
	}{
		{11 * time.Second, "0.10", 100_000, 1, false},
		{time.Minute, "0.11", 100_000, 1, false}, // not due yet
		{time.Hour, "0.123456", 123_456, 2, false},
		{24 * time.Hour, "0.12", 120_000, 3, true},
	} {
		e.fake.SetCost(id, step.cost)
		e.age(step.wait)
		e.check()
		if got := e.ledger(a.AccountID); got != step.ledger {
			t.Errorf("after %s: ledger %d, want %d", step.wait, got, step.ledger)
		}
		if n := e.num("SELECT count(*) FROM ledger_entries"); n != step.entries {
			t.Errorf("after %s: %d entries, want %d", step.wait, n, step.entries)
		}
		if ok, err := e.Settled(e.ctx, id); err != nil || ok != step.settled {
			t.Errorf("after %s: settled %v %v", step.wait, ok, err)
		}
	}
	e.check()
	if kinds := e.text("SELECT string_agg(kind, ',' ORDER BY id) FROM ledger_entries"); kinds != "usage,adjustment,adjustment" {
		t.Errorf("%s", kinds)
	}
}

func (e *env) observeNow(id string) error {
	run, err := e.Client.Run(e.ctx, id, 0)
	if err != nil {
		return err
	}
	return e.Observe(e.ctx, run)
}

func TestLedgerIsImmutable(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.exec("INSERT INTO ledger_entries (account_id, kind, amount_micros) VALUES ($1, 'credit', -5)", a.AccountID)
	for _, sql := range []string{"UPDATE ledger_entries SET amount_micros = 0", "DELETE FROM ledger_entries", "TRUNCATE ledger_entries"} {
		if _, err := e.Store.Pool.Exec(e.ctx, sql); err == nil {
			t.Errorf("%s worked", sql)
		}
	}
}

func TestMissedStagesCollapseAfterDowntime(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	id := e.start(a)
	e.age(72 * time.Hour)
	e.check()
	if ok, _ := e.Settled(e.ctx, id); !ok || e.ledger(a.AccountID) != 10_000 {
		t.Errorf("settled %v, ledger %d", ok, e.ledger(a.AccountID))
	}
}

func TestUnknownCostIsNotZero(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "missing"} }
	})
	id := e.start(a)
	e.age(72 * time.Hour)
	e.check()
	if ok, _ := e.Settled(e.ctx, id); ok || e.spend(a.AccountID) != 5_000_000 {
		t.Errorf("settled %v, held %d", ok, e.spend(a.AccountID))
	}
	e.fake.SetCost(id, "0.5")
	e.age(time.Hour)
	e.check()
	if ok, _ := e.Settled(e.ctx, id); !ok || e.ledger(a.AccountID) != 500_000 {
		t.Errorf("settled %v, ledger %d", ok, e.ledger(a.AccountID))
	}
}

func TestRunThatVanishedUpstreamNeedsAttention(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	known, unknown := e.start(a), e.start(a)
	e.must(e.observeNow(known))
	e.age(11 * time.Second)
	e.must(e.observeNow(known))
	e.fake.Forget(known)
	e.fake.Forget(unknown)
	e.age(2 * time.Hour)
	e.check()
	if ok, _ := e.Settled(e.ctx, known); !ok {
		t.Error("the last known cost was not final")
	}
	if p := e.text("SELECT problem FROM runs WHERE apify_run_id = $1", unknown); p == "" {
		t.Error("a run without a known cost was not flagged")
	}
	if e.spend(a.AccountID) != 5_010_000 {
		t.Errorf("spend %d", e.spend(a.AccountID))
	}
	e.must(e.ResolveCost(e.ctx, unknown, 30_000))
	if ok, _ := e.Settled(e.ctx, unknown); !ok || e.ledger(a.AccountID) != 40_000 {
		t.Errorf("settled %v ledger %d", ok, e.ledger(a.AccountID))
	}
	if err := e.ResolveCost(e.ctx, known, 1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a settled run was overridden: %v", err)
	}
}

func TestUpstreamTroubleDelaysSettlement(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.start(a)
	e.age(11 * time.Minute)
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool { fakeapify.Fail(w, 503, "down"); return true }
	})
	e.check()
	if e.ledger(a.AccountID) != 0 {
		t.Error("billed without an answer")
	}
	e.fake.Change(func() { e.fake.Intercept = nil })
	e.check() // leased: another worker may be on it
	if e.ledger(a.AccountID) != 0 {
		t.Error("the lease was ignored")
	}
	e.age(3 * time.Minute)
	e.check()
	if e.ledger(a.AccountID) != 10_000 {
		t.Errorf("ledger %d", e.ledger(a.AccountID))
	}
}

func TestConcurrentWorkersBillOnce(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 100)
	for range 12 {
		e.start(a)
	}
	e.age(time.Minute)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := e.CheckDue(e.ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := e.ledger(a.AccountID); got != 120_000 {
		t.Errorf("ledger %d", got)
	}
}

func TestResurrectedRunSettlesAgain(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 6)
	id := e.start(a)
	e.age(48 * time.Hour)
	e.check()
	limit, err := e.Resurrect(e.ctx, id, "", 0, 0)
	if err != nil || limit != 5_010_000 {
		t.Fatalf("limit %d, %v", limit, err)
	}
	if got := e.spend(a.AccountID); got != 5_010_000 {
		t.Errorf("held %d", got)
	}
	if ok, _ := e.Settled(e.ctx, id); ok {
		t.Error("a running run counts as settled")
	}
	e.fake.Finish(id, "SUCCEEDED", "0.40")
	e.age(48 * time.Hour)
	e.check()
	if got := e.ledger(a.AccountID); got != 400_000 {
		t.Errorf("ledger %d, want the whole cost once", got)
	}
	e.exec("UPDATE accounts SET spend_limit_micros = 400000")
	if _, err := e.Resurrect(e.ctx, id, "", 0, 0); !errors.Is(err, ErrOverLimit) {
		t.Errorf("resurrected over the limit: %v", err)
	}
}

func TestRunawayRunIsAborted(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.Change(func() { e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} } })
	id := e.start(a)
	e.fake.SetCost(id, "4.99")
	e.age(time.Minute)
	e.check()
	if s := e.status(); s != "RUNNING" {
		t.Fatalf("aborted below its limit: %s", s)
	}
	e.fake.SetCost(id, "5.01")
	e.age(time.Minute)
	e.check()
	if s := e.status(); s != "ABORTED" {
		t.Errorf("status %s", s)
	}
}

func TestReconcileFindsLostStarts(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.Change(func() {
		e.fake.AfterStart = func(http.ResponseWriter, *fakeapify.Run) bool { panic(http.ErrAbortHandler) }
	})
	p := e.begin(a)
	// The client's own text must not confuse the match.
	h := http.Header{"User-Agent": {"client " + TokenMarker + "forged"}}
	if _, _, err := e.Launch(e.ctx, p, "/v2/actors/actPublic1/runs", url.Values{}, h, nil); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("%v", err)
	}
	if e.spend(a.AccountID) != 5_000_000 {
		t.Error("the reservation was released although the run may exist")
	}
	e.fake.Change(func() { e.fake.AfterStart = nil })
	e.reconcile()
	if s := e.text("SELECT state FROM runs"); s != StateFinished {
		t.Errorf("state %s", s)
	}
	e.age(48 * time.Hour)
	e.check()
	if e.ledger(a.AccountID) != 10_000 || e.num("SELECT count(*) FROM unattributed_runs") != 0 {
		t.Error("the lost run was not billed to its account")
	}
}

func TestReconcileRecoversACrashDuringStart(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	never := e.begin(a)
	e.reconcile()
	if s := e.text("SELECT state FROM runs"); s != StateStarting {
		t.Fatalf("a fresh start became %s", s)
	}
	e.age(6 * time.Minute)
	e.reconcile()
	if s := e.text("SELECT state FROM runs"); s != StateUncertain {
		t.Fatalf("state %s", s)
	}
	e.age(10 * time.Minute)
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool { fakeapify.Fail(w, 500, "down"); return true }
	})
	if err := e.Reconcile(e.ctx); err == nil {
		t.Error("a failed listing was reported as complete")
	}
	if s := e.text("SELECT state FROM runs"); s != StateUncertain {
		t.Fatalf("freed without evidence: %s", s)
	}
	e.fake.Change(func() { e.fake.Intercept = nil })
	e.reconcile()
	if s := e.text("SELECT state FROM runs WHERE id = $1", never.ID); s != StateStartFailed {
		t.Errorf("state %s", s)
	}
	if e.spend(a.AccountID) != 0 {
		t.Error("the reservation was kept")
	}
}

func TestReconcileAttributesChildRuns(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	parent := e.start(a)
	child := e.fake.Start("actPublic2", parent, "0.02")
	grandchild := e.fake.Start("actPublic2", child, "0.03")
	stranger := e.fake.Start("actPublic2", "", "0.07")
	strangerChild := e.fake.Start("actPublic2", stranger, "0.08")
	e.reconcile()
	e.age(48 * time.Hour)
	e.check()
	if got := e.ledger(a.AccountID); got != 60_000 {
		t.Errorf("ledger %d", got)
	}
	if p := e.text("SELECT parent_run_id FROM runs WHERE apify_run_id = $1", grandchild); p != child {
		t.Errorf("parent %s", p)
	}
	if n := e.num("SELECT count(*) FROM unattributed_runs WHERE resolved_at IS NULL"); n != 2 {
		t.Fatalf("%d unattributed", n)
	}
	b := e.account("Beta", 50)
	e.must(e.Assign(e.ctx, stranger, b.AccountID))
	if err := e.Assign(e.ctx, stranger, a.AccountID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("assigned twice: %v", err)
	}
	e.reconcile()
	e.age(48 * time.Hour)
	e.check()
	if got := e.ledger(b.AccountID); got != 150_000 {
		t.Errorf("ledger %d; the child of an assigned run belongs to the same account", got)
	}
	if n := e.num("SELECT count(*) FROM unattributed_runs WHERE resolved_at IS NULL"); n != 0 {
		t.Errorf("%s is still open", strangerChild)
	}
}

func TestDismissUnattributedRun(t *testing.T) {
	e := newEnv(t)
	id := e.fake.Start("actPublic2", "", "0.07")
	e.reconcile()
	e.must(e.Dismiss(e.ctx, id))
	e.reconcile()
	if n := e.num("SELECT count(*) FROM unattributed_runs WHERE resolved_at IS NULL"); n != 0 {
		t.Error("a dismissed run came back")
	}
}

func TestReconcilePagesThroughLongLists(t *testing.T) {
	e := newEnv(t)
	for i := range 7 {
		e.fake.Start("actPublic2", "", fmt.Sprintf("0.0%d", i))
	}
	e.listPage = 3
	e.reconcile()
	if n := e.num("SELECT count(*) FROM unattributed_runs"); n != 7 {
		t.Errorf("%d found", n)
	}
	lists := 0
	for _, r := range e.fake.Requests() {
		if r.Path == "/v2/actor-runs" {
			lists++
			if !strings.Contains(r.Query, "startedAfter=") {
				t.Error("unbounded listing")
			}
		}
	}
	if lists != 3 {
		t.Errorf("%d list requests", lists)
	}
}

func TestBudgetClampedRunsAreNotShared(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 3)
	a.CacheKey = make([]byte, 32)
	p := e.begin(a)
	if p.MaxMicros != 3_000_000 || e.num("SELECT count(*) FROM cache_entries") != 0 {
		t.Error("a run cut short by one account's budget would answer others")
	}
}

// The start and the reconciler can both attach a run. The slower one holds an
// old copy of it.
func TestLateAttachDoesNotUndoProgress(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	id := e.start(a)
	old, err := e.Client.Run(e.ctx, id, 0)
	old = need(t, old, err)
	e.fake.Forget(id)
	e.age(time.Minute)
	e.check()
	e.must(e.attach(e.ctx, e.text("SELECT id FROM runs"), old))
	if p := e.text("SELECT state || ' ' || problem FROM runs"); p != StateFinished+" "+ProblemMissing {
		t.Errorf("the run is %q again", p)
	}
}
