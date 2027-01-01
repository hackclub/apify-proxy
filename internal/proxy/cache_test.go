package proxy

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

const (
	runs1 = "/v2/acts/actPublic1/runs"
	sync1 = "/v2/acts/actPublic1/run-sync-get-dataset-items"
)

func (r reply) cache() string { return r.header.Get("X-Apify-Proxy-Cache") }

func (c *caller) wantCache(verdict string, path, body string, header ...string) reply {
	c.env.t.Helper()
	r := c.want(201, "POST", path, body, header...)
	if r.cache() != verdict {
		c.env.t.Fatalf("POST %s %s: cache %q, want %s", path, body, r.cache(), verdict)
	}
	return r
}

func (e *env) wantRuns(n int) {
	e.t.Helper()
	if got := len(e.fake.Runs()); got != n {
		e.t.Fatalf("%d runs reached upstream, want %d", got, n)
	}
}

func TestSyncCacheIsSharedBetweenAccounts(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	first := a.wantCache("MISS", sync1, `{"q":"secret-query-example","n":1}`)
	hit := b.wantCache("HIT", sync1+"?format=json", `{"n":1, "q":"secret-query-example"}`)
	if hit.body != first.body || hit.header.Get("X-Apify-Proxy-Run-Id") == "" {
		t.Errorf("%q %v", hit.body, hit.header)
	}
	b.wantCache("MISS", sync1, `{"n":2}`)
	e.wantRuns(2)
	if n := e.count("SELECT count(*) FROM cache_events WHERE account_id = $1", b.account); n != 1 {
		t.Errorf("%d hits recorded", n)
	}
	for _, table := range []string{"cache_entries", "cache_events", "runs"} {
		if e.count("SELECT count(*) FROM "+table+" x WHERE x::text LIKE '%secret-query%'") != 0 {
			t.Errorf("raw input stored in %s", table)
		}
	}
}

func TestAsyncHitGrantsReadAccessOnly(t *testing.T) {
	e := newEnv(t)
	a, b, other := e.caller("Alpha"), e.caller("Beta"), e.caller("Gamma")
	orig := a.wantCache("MISS", runs1, "{}", "User-Agent", "alpha-client")
	hit := b.wantCache("HIT", runs1, "{}")
	id := hit.id(t)
	if id != orig.id(t) {
		t.Fatal("a different run was returned")
	}
	d := hit.data(t)
	if d["status"] != "SUCCEEDED" || d["usageTotalUsd"] != 0.0 || strings.Contains(hit.body, "alpha-client") || strings.Contains(hit.body, "192.0.2.10") {
		t.Errorf("%s", hit.body)
	}
	ds, kv := d["defaultDatasetId"].(string), d["defaultKeyValueStoreId"].(string)
	b.want(200, "GET", "/v2/actor-runs/"+id, "")
	b.want(200, "GET", "/v2/datasets/"+ds+"/items", "")
	b.want(200, "GET", "/v2/key-value-stores/"+kv+"/records/INPUT", "")
	b.want(403, "POST", "/v2/datasets/"+ds+"/items", "[]")
	b.want(403, "DELETE", "/v2/datasets/"+ds, "")
	b.want(403, "POST", "/v2/actor-runs/"+id+"/abort", "")
	other.want(404, "GET", "/v2/datasets/"+ds+"/items", "")
	if n := e.count("SELECT count(*) FROM resource_grants WHERE expires_at > now() + interval '23 hours'"); n != 3 {
		t.Errorf("%d grants", n)
	}
	if items := b.want(200, "GET", "/v2/actor-runs", "").items(t); len(items) != 0 {
		t.Errorf("another account's run is listed: %v", items)
	}
}

func TestExpiredGrantEndsAccess(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	id := b.wantCache("HIT", runs1, "{}").id(t)
	if _, err := e.store.Pool.Exec(e.ctx, "UPDATE resource_grants SET expires_at = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	b.want(404, "GET", "/v2/actor-runs/"+id, "")
	b.wantCache("HIT", runs1, "{}")
	b.want(200, "GET", "/v2/actor-runs/"+id, "")
}

func TestUncacheableResults(t *testing.T) {
	for name, o := range map[string]fakeapify.Outcome{
		"failed":     {Status: "FAILED"},
		"aborted":    {Status: "ABORTED"},
		"timed out":  {Status: "TIMED-OUT"},
		"empty":      {Items: "[]"},
		"error only": {Items: `[{"error":"blocked"},{"error":"blocked"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fake.Plan = func(string, []byte) fakeapify.Outcome { return o }
			a := e.caller("Alpha")
			a.wantCache("MISS", runs1, "{}")
			a.wantCache("MISS", runs1, "{}")
			e.wantRuns(2)
		})
	}
}

func TestCacheControl(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	a.wantCache("BYPASS", runs1, "{}", "Cache-Control", "no-store")
	a.wantCache("MISS", runs1, "{}")
	a.wantCache("BYPASS", runs1, "{}", "Cache-Control", "no-store")
	a.wantCache("BYPASS", runs1, "{}", "Cache-Control", "no-cache")
	fresh := e.upstream(3).ID
	if got := a.wantCache("HIT", runs1, "{}").id(t); got != fresh {
		t.Errorf("no-cache did not refresh the entry: %s, want %s", got, fresh)
	}
	a.wantCache("BYPASS", runs1, "{}", "Cache-Control", "max-age=0")
	a.wantCache("HIT", runs1, "{}", "Cache-Control", "max-age=60")
	a.wantCache("BYPASS", runs1+"?webhooks=W10", "{}")
	e.age(2 * time.Minute)
	a.wantCache("MISS", runs1, "{}", "Cache-Control", "max-age=60")
}

// age moves every run into the past, upstream and in the database.
func (e *env) age(d time.Duration) {
	e.t.Helper()
	e.fake.Age(d)
	if _, err := e.store.Pool.Exec(e.ctx, `UPDATE runs SET started_at = started_at - $1::interval, finished_at = finished_at - $1::interval,
		created_at = created_at - $1::interval, check_at = check_at - $1::interval, reopened_at = reopened_at - $1::interval`, d); err != nil {
		e.t.Fatal(err)
	}
}

func TestCacheTTL(t *testing.T) {
	e := newEnv(t)
	hour, zero := int64(3600), int64(0)
	a := e.caller("Alpha")
	short := e.caller("Short", func(n *store.NewAccount) { n.CacheTTLSeconds = &hour })
	off := e.caller("Off", func(n *store.NewAccount) { n.CacheTTLSeconds = &zero })
	a.wantCache("MISS", runs1, "{}")
	off.wantCache("BYPASS", runs1, "{}")
	e.age(2 * time.Hour)
	a.wantCache("HIT", runs1, "{}")
	short.wantCache("MISS", runs1, "{}")
	e.age(25 * time.Hour)
	a.wantCache("MISS", runs1, "{}")
}

func TestStaleEntriesAreDropped(t *testing.T) {
	for name, spoil := range map[string]func(e *env, a *caller, id string){
		"run gone":     func(e *env, _ *caller, id string) { e.fake.Forget(id) },
		"dataset gone": func(e *env, _ *caller, _ string) { e.fake.DeleteStorage(e.upstream(0).Dataset) },
		"owner wrote to the dataset": func(e *env, a *caller, _ string) {
			a.want(201, "POST", "/v2/datasets/"+e.upstream(0).Dataset+"/items", `[{"changed":1}]`)
		},
		"owner changed a record": func(e *env, a *caller, _ string) {
			a.want(201, "PUT", "/v2/key-value-stores/"+e.upstream(0).Store+"/records/OUTPUT", `1`)
		},
		"owner resurrected the run": func(e *env, a *caller, id string) {
			a.want(200, "POST", "/v2/actor-runs/"+id+"/resurrect", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, b := e.caller("Alpha"), e.caller("Beta")
			id := a.wantCache("MISS", runs1, "{}").id(t)
			b.wantCache("HIT", runs1, "{}")
			spoil(e, a, id)
			b.wantCache("MISS", runs1, "{}")
		})
	}
}

func TestPrivateActorCacheNeedsAGrant(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	if err := tenant.Grant(e.ctx, e.store.Pool, a.account, tenant.GrantActor, "actPrivate1", nil); err != nil {
		t.Fatal(err)
	}
	a.wantCache("MISS", "/v2/acts/actPrivate1/runs", "{}")
	b.want(404, "POST", "/v2/acts/actPrivate1/runs", "{}")
}

// Two proxies on one database stand for two server processes.
func TestConcurrentIdenticalRequestsStartOneRun(t *testing.T) {
	for name, path := range map[string]string{"sync": sync1, "async": runs1} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: 300 * time.Millisecond} }
			second := New(e.h.Options)
			e.srv.Config.Handler = alternate(e.h, second)
			callers := []*caller{e.caller("Alpha"), e.caller("Beta"), e.caller("Gamma")}
			var wg sync.WaitGroup
			var mu sync.Mutex
			got := map[string]int{}
			for i := range 15 {
				wg.Go(func() {
					r, err := callers[i%3].try("POST", path, "{}")
					mu.Lock()
					defer mu.Unlock()
					if err != nil || r.status != 201 {
						t.Errorf("%d %s %v", r.status, r.body, err)
					}
					got[r.cache()]++
				})
			}
			wg.Wait()
			if got["MISS"] != 1 || got["HIT"] != 14 {
				t.Errorf("%v", got)
			}
			e.wantRuns(1)
		})
	}
}

func alternate(a, b http.Handler) http.Handler {
	var mu sync.Mutex
	n := 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		h := a
		if n%2 == 0 {
			h = b
		}
		mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

func TestFollowersRecoverFromAFailedLeader(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	n := 0
	e.fake.Plan = func(string, []byte) fakeapify.Outcome {
		mu.Lock()
		defer mu.Unlock()
		if n++; n == 1 {
			return fakeapify.Outcome{Status: "FAILED", Delay: 200 * time.Millisecond}
		}
		return fakeapify.Outcome{Delay: 50 * time.Millisecond}
	}
	a := e.caller("Alpha")
	var wg sync.WaitGroup
	status := map[int]int{}
	for range 6 {
		wg.Go(func() {
			r, err := a.try("POST", sync1, "{}")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			status[r.status]++
		})
	}
	wg.Wait()
	if status[400] != 1 || status[201] != 5 {
		t.Errorf("%v", status)
	}
	e.wantRuns(2)
}

func TestRejectedLeaderDoesNotBlockTheKey(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	failing := true
	e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "POST" && failing {
			fakeapify.Fail(w, 500, "internal")
			return true
		}
		return false
	}
	a.want(500, "POST", runs1, "{}")
	failing = false
	a.wantCache("MISS", runs1, "{}")
}

func TestUpstreamTroubleDuringLookup(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	id := a.wantCache("MISS", runs1, "{}").id(t)
	broken := true
	e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "GET" && broken && strings.HasPrefix(r.URL.Path, "/v2/datasets/") {
			fakeapify.Fail(w, 500, "internal")
			return true
		}
		return false
	}
	a.want(201, "POST", runs1, "{}")
	broken = false
	if got := a.wantCache("HIT", runs1, "{}").id(t); got != id {
		t.Error("an upstream error threw a good cache entry away")
	}
}
