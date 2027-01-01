package runs

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/store"
)

const usd = money.MicrosPerUSD

// settle lets the due cost checks of every run happen.
func (e *env) settle(d time.Duration) {
	e.t.Helper()
	e.age(d)
	e.check()
}

func (e *env) wantBill(plain, account string, spent, billed int64) {
	e.t.Helper()
	k := need(e.t, first(e.Key(e.ctx, plain)), nil)
	if k.SpentMicros != spent*usd || k.BilledMicros != billed*usd || k.UnbilledMicros != (spent-billed)*usd || e.ledger(account) != billed*usd {
		e.t.Errorf("%+v, ledger %d; want %d spent and %d billed", k, e.ledger(account), spent, billed)
	}
}

// Apify charges more than a run was allowed. The organization still pays no
// more than the limit that a person agreed to.
func TestBillStopsAtTheLimitOfTheKey(t *testing.T) {
	e := newEnv(t)
	open := e.account("Alpha", 1000)
	s, plain := e.limitedKey(open, 10)
	e.plan("4", 0)
	var ids [3]string
	for i := range ids {
		ids[i] = e.start(s) // the last one may cost 2
		e.settle(time.Minute)
	}
	e.wantBill(plain, s.AccountID, 12, 10)
	// Later corrections, each read twice.
	for _, c := range []struct {
		cost          string
		spent, billed int64
	}{{"1", 9, 9}, {"7", 15, 10}} {
		e.fake.SetCost(ids[0], c.cost)
		e.settle(time.Hour + time.Minute)
		e.exec("UPDATE runs SET check_at = now()")
		e.check()
		e.wantBill(plain, s.AccountID, c.spent, c.billed)
		e.age(-time.Hour) // so that the next correction is still looked for
	}
	// Another key of the account is not limited by this one.
	e.plan("9", 0)
	e.start(open)
	e.settle(time.Minute)
	if got := e.ledger(open.AccountID); got != 19*usd {
		t.Errorf("billed %d", got)
	}
}

func TestRunsThatSettleTogetherStayWithinTheBill(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 10)
	s.MaxMicros = usd
	e.plan("3", 0)
	for range 8 {
		e.start(s)
	}
	e.age(time.Minute)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := e.CheckDue(e.ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	e.wantBill(plain, s.AccountID, 24, 10)
	for _, r := range e.fake.Runs() {
		e.fake.SetCost(r.ID, "1")
	}
	e.settle(2 * time.Hour)
	e.wantBill(plain, s.AccountID, 8, 8)
}

func TestChildAndRestartedRunsStayWithinTheBill(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 8)
	e.plan("1", -1)
	parent := e.start(s)
	child := e.fake.StartRunning("actPublic2", parent)
	e.reconcile()
	e.fake.Finish(child, "SUCCEEDED", "6")
	e.fake.Finish(parent, "SUCCEEDED", "1")
	e.check()
	e.settle(time.Minute)
	e.wantBill(plain, s.AccountID, 7, 7)
	limit, err := e.Resurrect(e.ctx, parent, s.KeyID, 0, 0)
	if err != nil || limit != 2*usd {
		t.Fatalf("%d %v", limit, err)
	}
	e.fake.Finish(parent, "SUCCEEDED", "9")
	e.settle(time.Minute)
	e.settle(time.Minute)
	e.wantBill(plain, s.AccountID, 15, 8)
}

// What a run starts belongs to the same organization as the run.
func TestChildOfAnUnclearRunIsHeldToo(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 8)
	e.plan("1", -1)
	parent := e.start(s)
	e.exec("UPDATE runs SET payer_org_id = NULL")
	child := e.fake.StartRunning("actPublic2", parent)
	e.reconcile()
	e.fake.Finish(child, "SUCCEEDED", "6")
	e.fake.Finish(parent, "SUCCEEDED", "1")
	e.check()
	e.settle(time.Minute)
	if n := e.num("SELECT count(*) FROM runs WHERE payer_org_id IS NULL AND cost_micros > 0"); n != 2 || e.ledger(s.AccountID) != 0 {
		t.Errorf("%d held, ledger %d", n, e.ledger(s.AccountID))
	}
	// Once it is clear, the limit of the key still caps the bill.
	e.plan("4", 0)
	e.exec("UPDATE api_keys SET max_spend_micros = 11000000")
	e.start(s)
	e.settle(time.Minute)
	e.exec("UPDATE api_keys SET max_spend_micros = 8000000")
	e.must(e.ResolvePayer(e.ctx, s.AccountID, true))
	e.wantBill(plain, s.AccountID, 11, 8)
}

func TestResolvedCostStaysWithinTheBill(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 5)
	e.plan("missing", 0)
	id := e.start(s)
	e.fake.Forget(id)
	e.settle(time.Minute)
	e.must(e.ResolveCost(e.ctx, id, 20*usd))
	e.wantBill(plain, s.AccountID, 20, 5)
}

// A run that goes on needs money for it, and room for the limit that Apify
// still has for it. Nothing may change before that is certain.
func TestReopenNeedsRoom(t *testing.T) {
	for name, c := range map[string]struct {
		month, key int64
		cost       string
		before     func(e *env, s Spec)
		runMax     int64
		want       error
	}{
		"the key has room":       {100, 20, "3", nil, 5, nil},
		"the limit is all spent": {100, 5, "5", nil, 5, ErrKeyLimit},
		"more than the limit":    {100, 5, "6", nil, 5, ErrKeyLimit},
		"the run has spent its":  {100, 20, "5", nil, 5, ErrRunLimit},
		"the key is held":        {100, 8, "1", func(e *env, s Spec) { e.begin(s) }, 5, ErrKeyLimit},
		"the month is held":      {6, 20, "1", func(e *env, s Spec) { e.begin(s) }, 5, ErrOverLimit},
		"the month was lowered":  {100, 20, "1", func(e *env, _ Spec) { e.exec("UPDATE accounts SET spend_limit_micros = 1000000") }, 5, ErrOverLimit},
		"runs may cost less now": {100, 20, "1", nil, 3, ErrRunLimit},
		"the account is stopped": {100, 20, "1", func(e *env, _ Spec) { e.exec("UPDATE accounts SET status = 'suspended'") }, 5, ErrSuspended},
		"last month, with room":  {6, 20, "1", func(e *env, _ Spec) { e.exec("UPDATE runs SET counted_at = now() - interval '40 days'") }, 5, nil},
		"last month, without any": {6, 20, "1", func(e *env, s Spec) {
			e.exec("UPDATE runs SET counted_at = now() - interval '40 days'")
			e.begin(s)
		}, 5, ErrOverLimit},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s, _ := e.limitedKey(e.account("Alpha", c.month), c.key)
			e.plan(c.cost, 0)
			id := e.start(s)
			e.settle(time.Minute)
			if c.before != nil {
				c.before(e, s)
			}
			e.exec("UPDATE accounts SET run_max_micros = $1", c.runMax*usd)
			e.exec("INSERT INTO cache_entries (key, run_id, state) SELECT sha256('example'), id, 'ready' FROM runs WHERE apify_run_id = $1", id)
			err := e.Reopen(e.ctx, id, s.KeyID)
			if !errors.Is(err, c.want) {
				t.Errorf("%v, want %v", err, c.want)
			}
			if got := e.text("SELECT r.state || ' ' || c.state FROM runs r JOIN cache_entries c ON c.run_id = r.id"); (got == "finished ready") != (c.want != nil) {
				t.Errorf("afterwards it is %s", got)
			}
			if got := e.spend(s.AccountID); c.want == nil && got != 5*usd {
				t.Errorf("the month holds %d", got)
			} else if c.month == 6 && got > 6*usd {
				t.Errorf("the month of 6 USD holds %d", got)
			}
		})
	}
}

// A run that is still going holds its limit already, so a reboot needs no more.
func TestReopenOfARunningRun(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 5), 5)
	e.plan("1", -1)
	id := e.start(s)
	// A lower limit per run is for what starts from now on.
	e.exec("UPDATE accounts SET run_max_micros = 1000000")
	e.must(e.Reopen(e.ctx, id, s.KeyID))
	if got := e.spend(s.AccountID); got != 5*usd {
		t.Errorf("holds %d", got)
	}
	// Once it has spent all of it there is nothing to go on with.
	e.exec("UPDATE runs SET observed_micros = reserved_micros")
	if err := e.Reopen(e.ctx, id, s.KeyID); !errors.Is(err, ErrOverLimit) {
		t.Errorf("%v", err)
	}
	// Last month's run counts for this month when it goes on.
	e.exec("UPDATE accounts SET run_max_micros = NULL")
	e.exec("UPDATE runs SET observed_micros = 0, counted_at = now() - interval '40 days'")
	e.must(e.Reopen(e.ctx, id, s.KeyID))
	if got := e.spend(s.AccountID); got != 5*usd {
		t.Errorf("holds %d of this month", got)
	}
	e.exec("UPDATE runs SET counted_at = now() - interval '40 days'")
	other := s
	other.MaxMicros = usd
	e.exec("UPDATE api_keys SET max_spend_micros = 100000000")
	e.begin(other)
	if err := e.Reopen(e.ctx, id, s.KeyID); !errors.Is(err, ErrOverLimit) {
		t.Errorf("%v", err)
	}
}

// Runs started by other runs have no limit at Apify. Starting one up again
// gives it one here.
func TestReopenedChildHoldsBudget(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 9), 20)
	e.plan("1", 0)
	parent := e.start(s)
	child := e.fake.Start("actPublic2", parent, "2")
	e.reconcile()
	e.settle(time.Minute)
	e.settle(time.Minute)
	if got := e.spend(s.AccountID); got != 3*usd {
		t.Fatalf("spent %d", got)
	}
	e.must(e.Reopen(e.ctx, child, s.KeyID))
	if got := e.spend(s.AccountID); got != 8*usd {
		t.Errorf("holds %d", got)
	}
	if limit, ok, err := e.costLimit(e.ctx, child); err != nil || !ok || limit != 7*usd {
		t.Errorf("%d %v %v", limit, ok, err)
	}
}

func TestReopenAndStartsShareTheMonth(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 9), 1000)
	e.plan("1", 0)
	id := e.start(s)
	e.settle(time.Minute)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { _, _ = e.Begin(e.ctx, s) })
		wg.Go(func() { _ = e.Reopen(e.ctx, id, s.KeyID) })
	}
	wg.Wait()
	if got := e.spend(s.AccountID); got > 9*usd {
		t.Errorf("the month of 9 USD holds %d", got)
	}
}

// pool makes two one-off tokens of one organization.
func (e *env) pool(monthUSD int64) (payer string, tokens [2]Spec, plain [2]string) {
	e.t.Helper()
	var a *store.Account
	err := e.Store.InTx(e.ctx, func(tx pgx.Tx) (err error) {
		a, err = store.TokenAccount(e.ctx, tx, "org_example", "Example", monthUSD*usd)
		return err
	})
	a = need(e.t, a, err)
	limit := 10 * usd
	for i := range tokens {
		k, p, err := store.IssueKey(e.ctx, e.Store.Pool, store.NewKey{AccountID: a.ID, Name: "token", MaxSpendMicros: &limit})
		k = need(e.t, k, err)
		tokens[i], plain[i] = Spec{AccountID: k.AccountID, KeyID: k.ID, ActorID: "actPublic1", MaxMicros: 5 * usd}, p
	}
	return a.ID, tokens, plain
}

func TestTokensShareTheMonthButNotTheirRuns(t *testing.T) {
	e := newEnv(t)
	payer, s, plain := e.pool(8)
	if s[0].AccountID == s[1].AccountID || s[0].AccountID == payer {
		t.Fatal("the tokens share an account")
	}
	e.plan("2", 0)
	parent := e.start(s[0]) // holds 5 of 8
	if p := e.begin(s[1]); p.MaxMicros != 3*usd {
		t.Errorf("the other token may spend %d", p.MaxMicros)
	}
	k := need(t, first(e.Key(e.ctx, plain[1])), nil)
	if k.Status != KeyMonthOver || k.LeftMicros() != 7*usd || k.Month.LimitMicros != 8*usd || k.Month.LeftMicros != 0 || k.NextRunMicros() != 0 || k.RunMaxMicros != 5*usd || !k.Month.ResetsAt.After(time.Now()) {
		t.Errorf("%+v", k)
	}
	if _, err := e.Begin(e.ctx, s[1]); !errors.Is(err, ErrOverLimit) {
		t.Errorf("%v", err)
	}
	// What the run starts belongs to the same token. The organization pays.
	child := e.fake.Start("actPublic2", parent, "1")
	e.reconcile()
	e.settle(time.Minute)
	e.settle(time.Minute)
	if got := e.text("SELECT account_id::text FROM runs WHERE apify_run_id = $1", child); got != s[0].AccountID {
		t.Error("the child run belongs to somebody else")
	}
	if e.ledger(payer) != 3*usd || e.ledger(s[0].AccountID) != 0 || e.spend(payer) != 6*usd {
		t.Errorf("%d %d %d", e.ledger(payer), e.ledger(s[0].AccountID), e.spend(payer))
	}
	if k := need(t, first(e.Key(e.ctx, plain[0])), nil); k.Status != KeyActive || k.NextRunMicros() != 2*usd || k.BilledMicros != 3*usd {
		t.Errorf("%+v", k)
	}
	e.must(e.Store.SuspendAccount(e.ctx, payer, "manual"))
	if _, err := e.Begin(e.ctx, s[0]); !errors.Is(err, ErrSuspended) {
		t.Errorf("%v", err)
	}
	if id, err := e.Store.Authenticate(e.ctx, plain[0]); err != nil || id == nil || !id.Suspended || id.PayerID != payer || id.AccountID != s[0].AccountID || id.AccountName != "Example (tokens)" {
		t.Errorf("%+v %v", id, err)
	}
}
