package runs

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
)

// gb is what a run with 1 GB reserves at least in these tests: 0.20 USD an
// hour for 30 seconds, rounded up.
const gb = 1667

// smallKey is a key with a limit in micro-USD, and a start with almost no
// charge limit and 1 GB of memory.
func (e *env) smallKey(s Spec, limit int64) (Spec, string) {
	e.t.Helper()
	k, plain, err := store.IssueKey(e.ctx, e.Store.Pool, store.NewKey{AccountID: s.AccountID, Name: "small", MaxSpendMicros: &limit})
	s.KeyID = need(e.t, k, err).ID
	s.MaxMicros, s.MemoryMB = 1, 1024
	return s, plain
}

// wantRefused checks that a start fails and leaves nothing behind.
func (e *env) wantRefused(s Spec, want error) {
	e.t.Helper()
	before := e.num("SELECT count(*) FROM runs")
	if p, err := e.Begin(e.ctx, s); !errors.Is(err, want) {
		e.t.Errorf("%+v, %v; want %v", p, err, want)
	}
	if n := e.num("SELECT count(*) FROM runs"); n != before {
		e.t.Errorf("a refused start was recorded")
	}
}

func TestMinReserve(t *testing.T) {
	s := &Service{ReserveMicros: 200_000, PollEvery: 30 * time.Second}
	for memory, want := range map[int64]int64{
		1024: gb, 2048: 3334, 4096: 6667, 32768: 53334, 128: 209,
		0: 6667, -5: 6667, // not known
		1:             209, // Apify has nothing smaller
		math.MaxInt64: maxReserve,
	} {
		if got := s.MinReserve(memory); got != want {
			t.Errorf("%d MB reserve %d, want %d", memory, got, want)
		}
	}
	s.PollEvery = time.Hour
	if got := s.MinReserve(1024); got != 200_000 {
		t.Errorf("an hour: %d", got)
	}
	s.WorkerEvery = time.Hour
	if got := s.MinReserve(1024); got != 400_000 {
		t.Errorf("a slow worker: %d", got)
	}
	s.ReserveMicros, s.PollEvery, s.WorkerEvery = math.MaxInt64, math.MaxInt64, math.MaxInt64
	if got := s.MinReserve(math.MaxInt64); got != maxReserve {
		t.Errorf("%d", got)
	}
	s.ReserveMicros, s.PollEvery, s.WorkerEvery = 1, 1, 0
	if got := s.MinReserve(128); got != 1 {
		t.Errorf("rounded to %d", got)
	}
}

func TestTinyLimitReservesMore(t *testing.T) {
	e := newEnv(t)
	s, _ := e.smallKey(e.account("Alpha", 1000), 10_000)
	held := func() int64 {
		return e.num("SELECT reserved_micros FROM runs ORDER BY created_at DESC LIMIT 1")
	}
	if p := e.begin(s); p.MaxMicros != 1 || held() != gb {
		t.Errorf("limit %d, reserved %d", p.MaxMicros, held())
	}
	s.MaxMicros = gb + 1
	if p := e.begin(s); p.MaxMicros != gb+1 || held() != gb+1 {
		t.Errorf("limit %d, reserved %d", p.MaxMicros, held())
	}
	s.MaxMicros, s.MemoryMB = 1, 2048
	if p := e.begin(s); p.MaxMicros != 1 || held() != 2*gb {
		t.Errorf("limit %d, reserved %d", p.MaxMicros, held())
	}
	if got := e.spend(s.AccountID); got != 4*gb+1 {
		t.Errorf("the month holds %d", got)
	}
}

func TestReserveNeedsRoom(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	s, _ := e.smallKey(a, 2*gb-1)
	e.begin(s)
	e.wantRefused(s, ErrKeyLimit)
	s.MaxMicros = usd // asking for more does not help
	e.wantRefused(s, ErrKeyLimit)
	// Exactly enough is enough.
	e.exec("UPDATE api_keys SET max_spend_micros = $2 WHERE id = $1", s.KeyID, 2*gb)
	e.begin(s)

	s, _ = e.smallKey(a, usd)
	for set, want := range map[string]error{"run_max_micros": ErrRunRoom, "spend_limit_micros": ErrOverLimit} {
		used := int64(0)
		if want == ErrOverLimit {
			used = e.spend(a.AccountID)
		}
		e.exec("UPDATE accounts SET "+set+" = $1", used+gb-1)
		e.wantRefused(s, want)
		e.exec("UPDATE accounts SET "+set+" = $1", used+gb)
		p := e.begin(s)
		e.must(e.settleStart(e.ctx, p, StateStartFailed, "test"))
		e.exec("UPDATE accounts SET spend_limit_micros = 1000000000, run_max_micros = NULL")
	}
	e.exec("UPDATE api_keys SET run_max_micros = $2 WHERE id = $1", s.KeyID, gb-1)
	e.wantRefused(s, ErrRunRoom)
	s.MemoryMB = 512
	e.begin(s)
	s.MemoryMB = math.MaxInt64
	e.wantRefused(s, ErrOverLimit)
}

// The reservation is only held. What a run cost is billed as before.
func TestSettlementFreesTheReserve(t *testing.T) {
	e := newEnv(t)
	s, plain := e.smallKey(e.account("Alpha", 1000), gb+100)
	e.plan("0.0001", 0)
	e.start(s)
	e.wantRefused(s, ErrKeyLimit)
	e.settle(time.Minute)
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.SpentMicros != 100 || k.HeldMicros != 0 || k.BilledMicros != 100 || k.UnbilledMicros != 0 || e.ledger(s.AccountID) != 100 {
		t.Errorf("%+v, ledger %d", k, e.ledger(s.AccountID))
	}
	// A cost between the charge limit and the limit of the key is billed, and
	// one above the limit of the key is not.
	e.plan("0.002", 0)
	e.start(s)
	e.settle(time.Minute)
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.SpentMicros != 2100 || k.BilledMicros != gb+100 || k.UnbilledMicros != 2100-gb-100 || e.ledger(s.AccountID) != gb+100 {
		t.Errorf("%+v, ledger %d", k, e.ledger(s.AccountID))
	}
}

func TestOnlyALostAnswerKeepsTheReserve(t *testing.T) {
	e := newEnv(t)
	e.MaxOpenPerKey = 1
	s, _ := e.smallKey(e.account("Alpha", 1000), gb)
	launch := func(status int) {
		e.fake.Change(func() {
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == "POST" {
					fakeapify.Fail(w, status, "example")
				}
				return r.Method == "POST"
			}
		})
		_, _, err := e.Launch(e.ctx, e.begin(s), "/v2/actors/actPublic1/runs", url.Values{}, http.Header{}, nil)
		e.must(err)
	}
	launch(400)
	launch(400)
	launch(503)
	e.wantRefused(s, ErrKeyLimit)
	e.exec("UPDATE api_keys SET max_spend_micros = 1000000")
	e.wantRefused(s, ErrKeyRuns)
	e.age(time.Hour)
	e.reconcile() // the run does not exist
	e.begin(s)
}

// The reservation must not become a higher limit for the run.
func TestReserveIsNotTheLimit(t *testing.T) {
	e := newEnv(t)
	s, _ := e.smallKey(e.account("Alpha", 1000), usd)
	s.MaxMicros = 1000
	e.plan("0", -1)
	id, other := e.start(s), e.start(s)
	child := e.fake.StartRunning("actPublic2", other)
	e.fake.SetCost(id, "0.001")
	e.fake.SetCost(other, "0.0004")
	e.fake.SetCost(child, "0.0005")
	e.poll()
	e.wantStatus("RUNNING", id, other, child)
	e.fake.SetCost(id, "0.0011")
	e.fake.SetCost(child, "0.0007")
	e.poll()
	e.poll()
	e.wantStatus("ABORTED", id, other, child)
}

// Runs from before the upgrade have no separate limit.
func TestOldRunsHaveTheLimitThatTheyReserved(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	e.plan("1", -1)
	id := e.start(a)
	e.exec("UPDATE runs SET limit_micros = NULL, memory_mb = NULL")
	if limit, ok, err := e.costLimit(e.ctx, id); err != nil || !ok || limit != 5*usd {
		t.Errorf("%d %v %v", limit, ok, err)
	}
	e.fake.Finish(id, "SUCCEEDED", "1")
	e.settle(time.Minute)
	e.settle(time.Minute)
	e.must(e.Reopen(e.ctx, id, a.KeyID))
	if got := e.spend(a.AccountID); got != 5*usd {
		t.Errorf("holds %d", got)
	}
}

func TestOpenRunsOfAKey(t *testing.T) {
	e := newEnv(t)
	e.MaxOpenPerKey, e.MaxOpenPerAccount = 3, 5
	a := e.account("Alpha", 1000)
	s, plain := e.smallKey(a, 100*usd)
	b, _ := e.smallKey(a, 100*usd)
	e.plan("0", -1)
	parent := e.start(s)
	e.fake.StartRunning("actPublic2", parent)
	e.reconcile()
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.RunsFull || k.NextRunMicros() == 0 {
		t.Errorf("%+v", k)
	}
	p := e.begin(s)
	e.wantRefused(s, ErrKeyRuns) // the run, its child and a start
	if k := need(t, first(e.Key(e.ctx, plain)), nil); !k.RunsFull || k.NextRunMicros() != 0 || k.Status != KeyActive {
		t.Errorf("%+v", k)
	}
	e.must(e.settleStart(e.ctx, p, StateUncertain, "test"))
	e.wantRefused(s, ErrKeyRuns)
	// Another key has its own, until the account has too many.
	e.begin(b)
	e.begin(b)
	e.wantRefused(b, ErrAccountRuns)
	e.begin(e.account("Beta", 1000))
	// Last month's runs are still open.
	e.exec("UPDATE runs SET counted_at = counted_at - interval '40 days'")
	e.wantRefused(b, ErrAccountRuns)
	e.exec("UPDATE runs SET state = 'start_failed' WHERE id = $1", p.ID)
	e.begin(s)
	e.fake.Finish(parent, "SUCCEEDED", "0")
	e.poll()
	e.begin(s)
	e.MaxOpenPerKey, e.MaxOpenPerAccount = 0, 0
	for range 5 {
		e.begin(s)
	}
}

func TestTokensShareTheOpenRuns(t *testing.T) {
	e := newEnv(t)
	e.MaxOpenPerKey, e.MaxOpenPerAccount = 3, 4
	_, s, plain := e.pool(1000)
	for i := range s {
		s[i].MaxMicros = 1
		e.begin(s[i])
		e.begin(s[i])
	}
	e.wantRefused(s[0], ErrAccountRuns)
	e.wantRefused(s[1], ErrAccountRuns)
	if k := need(t, first(e.Key(e.ctx, plain[1])), nil); !k.RunsFull {
		t.Errorf("%+v", k)
	}
}

// Both ways to continue a run that has ended are like a new start.
func TestRestartReservesAndCounts(t *testing.T) {
	restart := map[string]func(e *env, id, key string) error{
		"reopen": func(e *env, id, key string) error { return e.Reopen(e.ctx, id, key) },
		"resurrect": func(e *env, id, key string) error {
			limit, err := e.Resurrect(e.ctx, id, key, 200, 0)
			if err == nil && limit != 200 {
				e.t.Errorf("the limit is %d, more than asked for", limit)
			}
			return err
		},
	}
	for name, again := range restart {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.MaxOpenPerKey, e.MaxOpenPerAccount = 2, 3
			a := e.account("Alpha", 1000)
			s, _ := e.smallKey(a, 100+gb-1)
			s.MaxMicros = 200
			e.plan("0.0001", 0)
			id := e.start(s)
			e.settle(time.Minute)
			refused := func(want error) {
				t.Helper()
				if err := again(e, id, s.KeyID); !errors.Is(err, want) {
					t.Errorf("%v, want %v", err, want)
				}
				if got := e.text("SELECT state FROM runs WHERE apify_run_id = $1", id); got != StateFinished {
					t.Errorf("a refused run is %s", got)
				}
			}
			refused(ErrKeyLimit)
			e.exec("UPDATE api_keys SET max_spend_micros = 1000000 WHERE id = $1", s.KeyID)
			e.exec("UPDATE accounts SET spend_limit_micros = $1", 100+gb-1)
			refused(ErrOverLimit)
			e.exec("UPDATE accounts SET spend_limit_micros = 1000000000, run_max_micros = $1", gb-1)
			refused(ErrRunRoom)
			e.exec("UPDATE accounts SET run_max_micros = NULL")
			// The open runs of the key that the run belongs to count, not of
			// the caller's.
			p := []*Pending{e.begin(s), e.begin(s)}
			refused(ErrKeyRuns)
			if err := again(e, id, a.KeyID); !errors.Is(err, ErrKeyRuns) {
				t.Errorf("through another key: %v", err)
			}
			e.must(e.settleStart(e.ctx, p[0], StateStartFailed, "test"))
			b := a
			b.MaxMicros = 1
			q := []*Pending{e.begin(b), e.begin(b)}
			refused(ErrAccountRuns)
			e.must(e.settleStart(e.ctx, q[0], StateStartFailed, "test"))
			e.must(again(e, id, s.KeyID))
			if got := e.num("SELECT reserved_micros FROM runs WHERE apify_run_id = $1", id); got != 100+gb {
				t.Errorf("reserves %d", got)
			}
			// It is open now, so it needs no more room to go on.
			e.must(again(e, id, s.KeyID))
			e.wantRefused(s, ErrKeyRuns)
		})
	}
}

// Apify keeps the old charge limit, so the reservation gives no room to go on.
func TestReopenNeedsRoomInTheChargeLimit(t *testing.T) {
	e := newEnv(t)
	s, _ := e.smallKey(e.account("Alpha", 1000), usd)
	s.MaxMicros = 100
	e.plan("0.0001", 0)
	id := e.start(s)
	e.settle(time.Minute)
	if err := e.Reopen(e.ctx, id, s.KeyID); !errors.Is(err, ErrRunLimit) {
		t.Errorf("%v", err)
	}
	if got := e.text("SELECT state FROM runs WHERE apify_run_id = $1", id); got != StateFinished {
		t.Errorf("a refused run is %s", got)
	}
}

func TestResurrectWithOtherMemory(t *testing.T) {
	e := newEnv(t)
	s, _ := e.smallKey(e.account("Alpha", 1000), 3*gb)
	e.plan("0", 0)
	id := e.start(s)
	e.settle(time.Minute)
	if _, err := e.Resurrect(e.ctx, id, s.KeyID, 1, 4096); !errors.Is(err, ErrKeyLimit) {
		t.Errorf("%v", err)
	}
	if _, err := e.Resurrect(e.ctx, id, s.KeyID, 1, 2048); err != nil {
		t.Error(err)
	}
	if got := e.num("SELECT reserved_micros FROM runs WHERE memory_mb = 2048"); got != 2*gb {
		t.Errorf("reserves %d", got)
	}
}

// Starts and restarts at the same moment see each other.
func TestConcurrentTinyStarts(t *testing.T) {
	for name, c := range map[string]struct{ limit, perKey, perAccount, want int64 }{
		"reserve": {10_000, 0, 0, 5},
		"key":     {usd, 7, 0, 7},
		"account": {usd, 0, 9, 9},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.MaxOpenPerKey, e.MaxOpenPerAccount = c.perKey, c.perAccount
			s, _ := e.smallKey(e.account("Alpha", 1000), c.limit)
			e.plan("0", 0)
			id := e.start(s)
			e.settle(time.Minute)
			var wg sync.WaitGroup
			var mu sync.Mutex
			errs := map[string]int{}
			note := func(err error) {
				mu.Lock()
				defer mu.Unlock()
				errs[fmt.Sprint(err)]++
			}
			for range 30 {
				wg.Go(func() { _, err := e.Begin(e.ctx, s); note(err) })
			}
			for range 3 {
				wg.Go(func() { note(e.Reopen(e.ctx, id, s.KeyID)) })
				wg.Go(func() { _, err := e.Resurrect(e.ctx, id, s.KeyID, 1, 0); note(err) })
			}
			wg.Wait()
			if n := e.num("SELECT count(*) FROM runs WHERE " + openRun); n != c.want {
				t.Errorf("%d open runs, want %d: %v", n, c.want, errs)
			}
			if got := e.spend(s.AccountID); got > c.limit {
				t.Errorf("a key of %d holds %d", c.limit, got)
			}
			if len(errs) != 2 {
				t.Errorf("%v", errs)
			}
		})
	}
}

func TestKeyWithTooLittleForAnyRunIsExhausted(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 1000)
	s, plain := e.smallKey(a, gb+208) // the smallest run needs 209
	e.begin(s)
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != KeyExhausted || k.LeftMicros() != 208 || k.NextRunMicros() != 0 {
		t.Errorf("%+v", k)
	}
	e.exec("UPDATE api_keys SET max_spend_micros = max_spend_micros + 1")
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != KeyActive || k.NextRunMicros() != 209 {
		t.Errorf("%+v", k)
	}
	e.exec("UPDATE accounts SET spend_limit_micros = $1", gb+208)
	if k := need(t, first(e.Key(e.ctx, plain)), nil); k.Status != KeyMonthOver {
		t.Errorf("%+v", k)
	}
	s.MemoryMB = 128
	e.wantRefused(s, ErrOverLimit)
}
