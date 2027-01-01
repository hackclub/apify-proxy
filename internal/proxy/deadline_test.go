package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

const lag = 1700 * time.Millisecond

func oneSecond(o *Options) { o.SyncTimeout = time.Second }

// slow delays matching upstream requests.
func (e *env) slow(method, part string) {
	e.fake.Change(func() {
		e.fake.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == method && strings.Contains(r.URL.Path, part) {
				time.Sleep(lag)
			}
			return false
		}
	})
}

func (e *env) finishesAfter(d time.Duration) {
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: d, Cost: "0.3"} }
	})
}

func (c *caller) wantTimeout(path, body string) {
	c.env.t.Helper()
	start := time.Now()
	r := c.do("POST", path, body)
	took := time.Since(start)
	if r.status != 408 || !strings.Contains(r.body, "run-timeout-exceeded") {
		c.env.t.Errorf("%d %s, want 408", r.status, r.body)
	}
	if took < 900*time.Millisecond || took > 1600*time.Millisecond {
		c.env.t.Errorf("answered after %s, want 1s", took)
	}
}

// wantBilled waits for every run to be recorded, and bills it.
func (e *env) wantBilled(runs, micros int) {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n := e.count("SELECT count(*) FROM runs WHERE apify_run_id IS NOT NULL")
		if n == runs && len(e.fake.Runs()) == runs {
			break
		}
		if time.Now().After(end) {
			e.t.Fatalf("%d of %d runs recorded", n, runs)
		}
	}
	e.fake.Change(func() { e.fake.Intercept = nil })
	e.age(48 * time.Hour)
	if _, err := e.h.Runs.CheckDue(e.ctx); err != nil {
		e.t.Fatal(err)
	}
	if n := e.count("SELECT coalesce(sum(amount_micros), 0)::int FROM ledger_entries"); n != micros {
		e.t.Errorf("billed %d, want %d", n, micros)
	}
}

func TestSyncDeadlineCold(t *testing.T) {
	for name, c := range map[string]struct {
		method, part string
		lasts        time.Duration
		runs         int
	}{
		"slow start":      {"POST", "/runs", 0, 1},
		"slow poll":       {"GET", "/actor-runs/", 50 * time.Millisecond, 1},
		"slow result":     {"GET", "/items", 0, 1},
		"long run":        {"GET", "/nothing", time.Hour, 1},
		"slow Actor read": {"GET", "/actors/", 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, oneSecond)
			e.finishesAfter(c.lasts)
			e.slow(c.method, c.part)
			e.caller("Alpha").wantTimeout(sync1, "{}")
			if c.runs == 0 {
				time.Sleep(lag)
				e.wantRuns(0)
				return
			}
			e.wantBilled(c.runs, 300_000)
		})
	}
}

func TestSyncDeadlineRecordForm(t *testing.T) {
	e := newEnv(t, oneSecond)
	e.slow("GET", "/records/")
	e.caller("Alpha").wantTimeout("/v2/acts/actPublic1/run-sync", "{}")
}

func TestSyncDeadlineCached(t *testing.T) {
	for name, c := range map[string]struct {
		part  string
		lasts time.Duration
	}{
		"finished, slow lookup":  {"/actor-runs/", 0},
		"finished, slow dataset": {"/items", 0},
		"in flight, slow poll":   {"/actor-runs/", 500 * time.Millisecond},
		"in flight, long run":    {"/nothing", time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, oneSecond)
			e.finishesAfter(c.lasts)
			a, b := e.caller("Alpha"), e.caller("Beta")
			a.wantCache("MISS", runs1, "{}")
			e.slow("GET", c.part)
			b.wantTimeout(sync1, "{}")
			e.wantBilled(1, 300_000)
			if n := e.count("SELECT count(*) FROM cache_events"); n != 0 && c.part != "/items" {
				t.Errorf("%d hits counted for a timeout", n)
			}
		})
	}
}

func TestSyncDeadlineBehindAnotherStart(t *testing.T) {
	e := newEnv(t, oneSecond)
	e.finishesAfter(0)
	e.slow("POST", "/runs")
	a, b := e.caller("Alpha"), e.caller("Beta")
	done := make(chan reply, 1)
	go func() { r, _ := a.try("POST", runs1, "{}"); done <- r }()
	e.eventually("the upstream start", func() bool {
		for _, req := range e.fake.Requests() {
			if req.Method == "POST" && strings.HasSuffix(req.Path, "/runs") {
				return true
			}
		}
		return false
	})
	b.wantTimeout(sync1, "{}")
	// Async starts have no such deadline.
	if r := <-done; r.status != 201 {
		t.Errorf("async start: %d %s", r.status, r.body)
	}
	e.wantBilled(1, 300_000)
}

func TestRetryAfterATimeoutFindsTheRun(t *testing.T) {
	e := newEnv(t, oneSecond)
	e.finishesAfter(0)
	e.slow("POST", "/runs")
	a := e.caller("Alpha")
	a.wantTimeout(sync1, "{}")
	// On a busy machine the rest of the start can take longer than one retry.
	r := a.do("POST", sync1, "{}")
	for range 3 {
		if r.status != 408 {
			break
		}
		r = a.do("POST", sync1, "{}")
	}
	if r.status != 201 || r.cache() != "HIT" {
		t.Errorf("%d %s %s", r.status, r.cache(), r.body)
	}
	e.wantRuns(1)
}

func TestSyncWithinTheDeadline(t *testing.T) {
	e := newEnv(t, oneSecond)
	e.finishesAfter(300 * time.Millisecond)
	a, b, c := e.caller("Alpha"), e.caller("Beta"), e.caller("Gamma")
	done := make(chan reply, 1)
	go func() { r, _ := a.try("POST", sync1, "{}"); done <- r }()
	e.eventually("the first run", func() bool { return len(e.fake.Runs()) == 1 })
	b.wantCache("HIT", sync1, "{}")
	if r := <-done; r.status != 201 || r.cache() != "MISS" {
		t.Errorf("%d %s", r.status, r.cache())
	}
	c.wantCache("HIT", sync1, "{}")
	e.wantBilled(1, 300_000)
}

// The deadline is for the run. A large result may take longer to download.
func TestDownloadMayOutlastTheDeadline(t *testing.T) {
	e := newEnv(t, oneSecond)
	e.finishesAfter(0)
	a := e.caller("Alpha")
	a.wantCache("MISS", runs1, "{}")
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/items") || r.URL.Query().Has("limit") {
				return false
			}
			for range 8 {
				_, _ = io.WriteString(w, `{"part":1}`)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(200 * time.Millisecond)
			}
			return true
		}
	})
	if r := a.wantCache("HIT", sync1, "{}"); strings.Count(r.body, "part") != 8 {
		t.Errorf("cut short: %s", r.body)
	}
}
