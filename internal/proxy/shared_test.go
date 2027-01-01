package proxy

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/cache"
	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// shared lists the paths of a run that a cache hit opens to others.
func shared(r fakeapify.Run) []string {
	return []string{"/v2/actor-runs/" + r.ID, "/v2/datasets/" + r.Dataset + "/items", "/v2/key-value-stores/" + r.Store + "/records/INPUT"}
}

func (c *caller) wantAll(status int, paths []string) {
	c.env.t.Helper()
	for _, p := range paths {
		if r := c.do("GET", p, ""); r.status != status {
			c.env.t.Errorf("GET %s = %d, want %d", p, r.status, status)
		}
	}
}

func TestChangingAResultEndsSharedAccess(t *testing.T) {
	for name, change := range map[string]func(a *caller, r fakeapify.Run){
		"update run": func(a *caller, r fakeapify.Run) {
			a.want(200, "PUT", "/v2/actor-runs/"+r.ID, `{"generalAccess":"RESTRICTED"}`)
		},
		"abort": func(a *caller, r fakeapify.Run) {
			a.want(200, "POST", "/v2/actor-runs/"+r.ID+"/abort", "")
		},
		"queue write": func(a *caller, r fakeapify.Run) {
			a.want(200, "PUT", "/v2/request-queues/"+r.Queue, `{"name":"example"}`)
		},
		"dataset write": func(a *caller, r fakeapify.Run) {
			a.want(201, "POST", "/v2/datasets/"+r.Dataset+"/items", `[{"private":1}]`)
		},
		"record write": func(a *caller, r fakeapify.Run) {
			a.want(201, "PUT", "/v2/key-value-stores/"+r.Store+"/records/OUTPUT", `1`)
		},
		"record delete": func(a *caller, r fakeapify.Run) {
			a.want(204, "DELETE", "/v2/key-value-stores/"+r.Store+"/records/INPUT", "")
		},
		"write through the run": func(a *caller, r fakeapify.Run) {
			a.want(201, "POST", "/v2/actor-runs/"+r.ID+"/dataset/items", `[{"private":1}]`)
		},
		"resurrect": func(a *caller, r fakeapify.Run) { a.want(200, "POST", "/v2/actor-runs/"+r.ID+"/resurrect", "") },
		"reboot":    func(a *caller, r fakeapify.Run) { a.want(200, "POST", "/v2/actor-runs/"+r.ID+"/reboot", "") },
		"metamorph": func(a *caller, r fakeapify.Run) {
			a.want(200, "POST", "/v2/actor-runs/"+r.ID+"/metamorph?targetActorId=actPublic2", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, b, c := e.caller("Alpha"), e.caller("Beta"), e.caller("Gamma")
			a.wantCache("MISS", runs1, `{"n":1}`)
			a.wantCache("MISS", runs1, `{"n":2}`)
			one, two := e.upstream(0), e.upstream(1)
			for _, who := range []*caller{b, c} {
				who.wantCache("HIT", runs1, `{"n":1}`)
				who.wantCache("HIT", runs1, `{"n":2}`)
				who.wantAll(200, shared(one))
			}
			change(a, one)
			b.wantAll(404, shared(one))
			c.wantAll(404, shared(one))
			// Nothing else changes.
			b.wantAll(200, shared(two))
			c.wantAll(200, shared(two))
			a.wantAll(200, shared(one)[:2])
			if n := e.count("SELECT count(*) FROM resource_grants"); n != 6 {
				t.Errorf("%d grants left, want the 6 of the other run", n)
			}
			b.wantCache("MISS", runs1, `{"n":1}`)
			b.wantAll(404, shared(one))
		})
	}
}

func TestDeletedRunEndsSharedAccess(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	id := a.wantCache("MISS", runs1, "{}").id(t)
	b.wantCache("HIT", runs1, "{}")
	run := e.upstream(0)
	e.age(48 * time.Hour)
	a.want(200, "GET", "/v2/actor-runs/"+id, "")
	b.wantAll(200, shared(run))
	a.want(204, "DELETE", "/v2/actor-runs/"+id, "")
	b.wantAll(404, shared(run))
}

func TestReadsKeepSharedAccess(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	b.wantCache("HIT", runs1, "{}")
	run := e.upstream(0)
	a.wantAll(200, shared(run))
	b.want(403, "POST", "/v2/datasets/"+run.Dataset+"/items", "[]")
	b.wantAll(200, shared(run))
	// A newer result does not change the older one.
	a.wantCache("BYPASS", runs1, "{}", "Cache-Control", "no-cache")
	b.wantAll(200, shared(run))
}

func TestManualGrantsOutliveAChange(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	run := e.upstream(0)
	// The operator's grant comes before the hit for one, and after it for the other.
	if err := tenant.Grant(e.ctx, e.store.Pool, b.account, "dataset", run.Dataset); err != nil {
		t.Fatal(err)
	}
	if err := tenant.Grant(e.ctx, e.store.Pool, b.account, tenant.GrantActor, "actPrivate1"); err != nil {
		t.Fatal(err)
	}
	b.wantCache("HIT", runs1, "{}")
	if err := tenant.Grant(e.ctx, e.store.Pool, b.account, tenant.GrantRun, run.ID); err != nil {
		t.Fatal(err)
	}
	a.want(201, "POST", "/v2/datasets/"+run.Dataset+"/items", `[{"x":1}]`)
	p := shared(run)
	b.wantAll(200, p[:2])
	b.wantAll(404, p[2:])
	b.want(201, "POST", "/v2/acts/actPrivate1/runs", "{}")
}

// The cleanup drops old entries before the grants that came from them expire.
func TestChangeEndsAccessWithoutACacheEntry(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	b.wantCache("HIT", runs1, "{}")
	if _, err := e.store.Pool.Exec(e.ctx, "DELETE FROM cache_entries"); err != nil {
		t.Fatal(err)
	}
	run := e.upstream(0)
	a.want(201, "POST", "/v2/datasets/"+run.Dataset+"/items", "[]")
	b.wantAll(404, shared(run))
}

// A lookup and a change can overlap in any order.
func TestStaleHitDoesNotGrantAccessAgain(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	run := e.upstream(0)
	who := &store.Identity{AccountID: b.account, KeyID: b.keyID}
	find := func() *cache.Hit {
		t.Helper()
		hit, err := e.h.cache.Find(e.ctx, e.key(), 24*time.Hour)
		if err != nil || hit == nil {
			t.Fatalf("%v %v", hit, err)
		}
		return hit
	}
	if err := e.h.cache.Use(e.ctx, who, find(), time.Hour); err != nil {
		t.Errorf("a fresh hit: %v", err)
	}
	stale := find()
	a.want(201, "POST", "/v2/datasets/"+run.Dataset+"/items", `[{"private":1}]`)
	if err := e.h.cache.Use(e.ctx, who, stale, time.Hour); err == nil {
		t.Error("a stale hit was used")
	}
	b.wantAll(404, shared(run))
	if n := e.count("SELECT count(*) FROM cache_events"); n != 1 {
		t.Errorf("%d hits counted", n)
	}
}

func (e *env) key() (k []byte) {
	e.t.Helper()
	if err := e.store.Pool.QueryRow(e.ctx, "SELECT key FROM cache_entries LIMIT 1").Scan(&k); err != nil {
		e.t.Fatal(err)
	}
	return k
}

func TestConcurrentHitsAndChanges(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	others := []*caller{e.caller("Beta"), e.caller("Gamma"), e.caller("Delta")}
	for i := range 6 {
		body, _ := json.Marshal(map[string]int{"n": i})
		id := a.wantCache("MISS", runs1, string(body)).id(t)
		run := e.upstream(len(e.fake.Runs()) - 1)
		if run.ID != id {
			t.Fatal("not the newest run")
		}
		var wg sync.WaitGroup
		for _, o := range others {
			wg.Go(func() {
				if r, err := o.try("POST", runs1, string(body)); err != nil || r.status != 201 {
					t.Errorf("%d %s %v", r.status, r.body, err)
				}
			})
		}
		wg.Go(func() {
			if r, err := a.try("POST", "/v2/actor-runs/"+id+"/dataset/items", "[]"); err != nil || r.status != 201 {
				t.Errorf("%d %v", r.status, err)
			}
		})
		wg.Wait()
		for _, o := range others {
			o.wantAll(404, shared(run))
		}
	}
}
