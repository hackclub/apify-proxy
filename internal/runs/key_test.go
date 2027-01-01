package runs

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/store"
)

// limitedKey adds a key with its own limit, and returns a start with it.
func (e *env) limitedKey(s Spec, limitUSD int64) (Spec, string) {
	e.t.Helper()
	limit := limitUSD * money.MicrosPerUSD
	k, plain, err := store.IssueKey(e.ctx, e.Store.Pool, store.NewKey{AccountID: s.AccountID, Name: "limited", MaxSpendMicros: &limit})
	s.KeyID = need(e.t, k, err).ID
	return s, plain
}

func (e *env) plan(cost string, delay time.Duration) {
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: cost, Delay: delay} }
	})
}

func TestConcurrentStartsShareTheLimitOfAKey(t *testing.T) {
	e := newEnv(t)
	s, _ := e.limitedKey(e.account("Alpha", 1000), 10)
	s.MaxMicros = 3 * money.MicrosPerUSD
	var wg sync.WaitGroup
	var held atomic.Int64
	for range 20 {
		wg.Go(func() {
			p, err := e.Begin(e.ctx, s)
			if err == nil && p != nil {
				held.Add(p.MaxMicros)
			} else if !errors.Is(err, ErrKeyLimit) {
				t.Errorf("%v", err)
			}
		})
	}
	wg.Wait()
	if held.Load() != 10*money.MicrosPerUSD {
		t.Errorf("20 starts hold %d of a limit of 10 USD", held.Load())
	}
	if n := e.num("SELECT sum(reserved_micros) FROM runs"); n != 10*money.MicrosPerUSD {
		t.Errorf("%d reserved", n)
	}
}

func TestKeyLimitLastsAcrossRunsAndMonths(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 10)
	e.plan("4", 0)
	e.start(s)
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.SpentMicros+k.HeldMicros != 5_000_000 {
		t.Errorf("%+v", k)
	}
	e.age(time.Minute)
	e.check()
	// The month is over, but not the life of the key.
	e.exec("UPDATE runs SET counted_at = counted_at - interval '40 days'")
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.SpentMicros != 4_000_000 || k.HeldMicros != 0 || k.LeftMicros() != 6_000_000 || k.Status != KeyActive {
		t.Errorf("%+v", k)
	}
	if p := e.begin(s); p.MaxMicros != 5_000_000 {
		t.Errorf("second run may cost %d", p.MaxMicros)
	}
	p := e.begin(s)
	if p.MaxMicros != 1_000_000 {
		t.Errorf("third run may cost %d", p.MaxMicros)
	}
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != KeyExhausted || k.HeldMicros != 6_000_000 {
		t.Errorf("%+v", k)
	}
	if _, err := e.Begin(e.ctx, s); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("%v", err)
	}
	// A start that failed gives its part back.
	e.must(e.settleStart(e.ctx, p, StateStartFailed, "test"))
	if p := e.begin(s); p.MaxMicros != 1_000_000 {
		t.Errorf("after a failed start: %d", p.MaxMicros)
	}
}

// first drops an error that the following check of the value would show anyway.
func first[T any](v *T, _ error) *T { return v }

func TestTighterLimitWins(t *testing.T) {
	e := newEnv(t)
	poor := e.account("Alpha", 2)
	s, _ := e.limitedKey(poor, 10)
	if p := e.begin(s); p.MaxMicros != 2_000_000 {
		t.Errorf("monthly limit: %d", p.MaxMicros)
	}
	if _, err := e.Begin(e.ctx, s); !errors.Is(err, ErrOverLimit) {
		t.Errorf("%v", err)
	}
	// Another key of the account is not held back by this one's limit.
	rich := e.account("Beta", 100)
	s, _ = e.limitedKey(rich, 1)
	e.begin(s)
	if _, err := e.Begin(e.ctx, s); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("%v", err)
	}
	if p := e.begin(rich); p.MaxMicros != 5_000_000 {
		t.Errorf("%d", p.MaxMicros)
	}
}

func TestEndedKeyCannotStart(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 100), 10)
	// Both can happen between the authentication and the start.
	for set, want := range map[string]string{"expires_at = now()": KeyExpired, "revoked_at = now()": KeyRevoked} {
		e.exec("UPDATE api_keys SET "+set+" WHERE id = $1", s.KeyID)
		if _, err := e.Begin(e.ctx, s); !errors.Is(err, ErrKeyEnded) {
			t.Errorf("%s: %v", set, err)
		}
		if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != want {
			t.Errorf("%s: %s", set, k.Status)
		}
		e.exec("UPDATE api_keys SET expires_at = NULL, revoked_at = NULL")
	}
	if _, err := e.Key(e.ctx, "apx_unknown"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("%v", err)
	}
}

func TestChildRunCannotPassTheLimitOfTheKey(t *testing.T) {
	e := newEnv(t)
	s, plain := e.limitedKey(e.account("Alpha", 1000), 8)
	e.plan("1", -1)
	parent := e.start(s) // holds 5 of 8
	child := e.fake.StartRunning("actPublic2", parent)
	e.fake.SetCost(child, "2.9")
	e.reconcile()
	e.check()
	status := func(id string) string {
		for _, r := range e.fake.Runs() {
			if r.ID == id {
				return r.Status
			}
		}
		return ""
	}
	if status(child) != "RUNNING" {
		t.Fatalf("a child within the limit is %s", status(child))
	}
	e.fake.SetCost(child, "3.5")
	e.fake.SetCost(parent, "4.6")
	e.age(time.Minute)
	e.check()
	e.age(time.Minute)
	e.check()
	if status(child) == "RUNNING" {
		t.Error("the child went on past the limit of the key")
	}
	// The child used up part of what the parent had reserved.
	if status(parent) == "RUNNING" {
		t.Error("the parent went on although both together are past the limit")
	}
	if _, err := e.Begin(e.ctx, s); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("%v", err)
	}
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != KeyExhausted {
		t.Errorf("%+v", k)
	}
}

func TestReopenedRunStaysWithinTheLimitOfItsKey(t *testing.T) {
	e := newEnv(t)
	open := e.account("Alpha", 1000)
	s, _ := e.limitedKey(open, 10)
	e.plan("3", 0)
	id := e.start(s)
	e.age(time.Minute)
	e.check()
	e.exec("UPDATE accounts SET run_max_micros = 20000000")
	limit, err := e.Resurrect(e.ctx, id, s.KeyID, 0, 0)
	if err != nil || limit != 10_000_000 {
		t.Errorf("resurrected with %d, %v", limit, err)
	}
	if _, err := e.Begin(e.ctx, s); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("the restarted run holds nothing: %v", err)
	}
	e.age(time.Minute)
	e.check()
	// The rest of the limit goes to another run. Then 3 + 7 are in use.
	s.MaxMicros = 7_000_000
	e.begin(s)
	e.exec("UPDATE accounts SET run_max_micros = NULL")
	if _, err := e.Resurrect(e.ctx, id, s.KeyID, 0, 0); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("resurrect: %v", err)
	}
	if err := e.Reopen(e.ctx, id, s.KeyID); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("reopen: %v", err)
	}
}

func TestLimitedKeyCannotSpendThroughAnotherKeysRun(t *testing.T) {
	e := newEnv(t)
	open := e.account("Alpha", 1000)
	s, _ := e.limitedKey(open, 1)
	id := e.start(open)
	e.age(time.Minute)
	e.check()
	if _, err := e.Resurrect(e.ctx, id, s.KeyID, 0, 0); !errors.Is(err, ErrOtherKey) {
		t.Errorf("%v", err)
	}
	if err := e.Reopen(e.ctx, id, s.KeyID); !errors.Is(err, ErrOtherKey) {
		t.Errorf("%v", err)
	}
	if err := e.Reopen(e.ctx, id, open.KeyID); err != nil {
		t.Errorf("the key itself: %v", err)
	}
}
