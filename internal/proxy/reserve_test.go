package proxy

import (
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

func (e *env) endless() {
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "0", Delay: -1} }
	})
}

// A run reserves for the memory that it will have, wherever that is set.
func TestReserveFitsTheMemory(t *testing.T) {
	const actor, task = "/v2/actors/actPublic1/runs", "/v2/actor-tasks/task1/runs"
	for name, c := range map[string]struct {
		path        string
		actor, task int
		want        int
	}{
		"the request":                {actor + "?memory=1024&", 4096, 0, 1667},
		"the request, for a task":    {task + "?memory=1024&", 4096, 8192, 1667},
		"the Actor":                  {actor + "?", 2048, 0, 3334},
		"the task":                   {task + "?", 1024, 2048, 3334},
		"the Actor of the task":      {task + "?", 2048, 0, 3334},
		"nobody knows":               {actor + "?", 0, 0, 6667},
		"nobody knows, for the task": {task + "?", 0, 0, 6667},
		"a lot":                      {actor + "?memory=32768&", 0, 0, 53334},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.endless()
			e.fake.Change(func() { e.fake.Memory = map[string]int{"actPublic1": c.actor, "task1": c.task} })
			a := e.caller("Alpha")
			if err := tenant.Grant(e.ctx, e.store.Pool, a.account, tenant.GrantTask, "task1"); err != nil {
				t.Fatal(err)
			}
			a.want(201, "POST", c.path+"maxTotalChargeUsd=0.000001", "{}")
			if got := e.count("SELECT reserved_micros FROM runs"); got != c.want {
				t.Errorf("reserved %d, want %d", got, c.want)
			}
			if got := e.upstream(0).MaxCharge; got != "0.000001" {
				t.Errorf("upstream got the limit %s", got)
			}
		})
	}
}

func TestUnreadableMemoryIsRefused(t *testing.T) {
	e := newEnv(t)
	a := e.starter()
	for _, v := range startVariants() {
		for _, q := range []string{"memory=", "memory=0", "memory=-1024", "memory=1.5", "memory=1e3", "memory=abc", "memory=99999999999999999999", "memory=128&memory=32768"} {
			if r := a.do(v.method, v.path()+"?"+q, ""); r.status != 400 || !strings.Contains(r.body, "invalid-value") {
				t.Errorf("%s?%s = %d %s", v.path(), q, r.status, r.body)
			}
		}
	}
	// No limit has room for this.
	if r := a.want(402, "POST", runs1+"?memory=9223372036854775807", "{}"); !strings.Contains(r.body, "spend-limit-reached") {
		t.Error(r.body)
	}
	e.wantRuns(0)
}

func TestReserveErrorsOverHTTP(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Runs.MaxOpenPerKey, o.Runs.MaxOpenPerAccount = 1, 2 })
	e.endless()
	all := e.caller("Alpha")
	c := all.limited(5_000_000, 1000)
	if r := c.want(402, "POST", runs1+"?memory=1024", "{}"); !strings.Contains(r.body, "run-limit-reached") || !strings.Contains(r.body, "memory") {
		t.Error(r.body)
	}
	id := c.want(201, "POST", runs1+"?memory=128", "{}").id(t)
	refused := func(c *caller, path, who string) {
		t.Helper()
		if r := c.want(429, "POST", path, `{"n":1}`); !strings.Contains(r.body, "too-many-open-runs") || !strings.Contains(r.body, who) {
			t.Error(r.body)
		}
	}
	refused(c, runs1+"?memory=128", "API key")
	all.want(201, "POST", runs1, `{"n":2}`)
	refused(e.sameAccount(all), runs1, "account")
	// A shared result opens no run.
	all.wantCache("HIT", runs1, `{"n":2}`)
	c.want(200, "POST", "/v2/actor-runs/"+id+"/abort", "")
	// The end made room for one run, which is either a new one or this one.
	c.want(201, "POST", runs1+"?memory=128", `{"n":3}`)
	refused(c, "/v2/actor-runs/"+id+"/resurrect", "API key")
	refused(c, "/v2/actor-runs/"+id+"/reboot", "API key")
}

// sameAccount returns the same tenant with one more key.
func (e *env) sameAccount(c *caller) *caller { return c.limited(5_000_000, 0) }

func TestResurrectOverHTTPReservesForItsMemory(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	id := a.want(201, "POST", runs1+"?memory=1024&waitForFinish=5", "{}").id(t)
	path := "/v2/actor-runs/" + id + "/resurrect?maxTotalChargeUsd=0.010001"
	a.want(400, "POST", path+"&memory=x", "")
	if s, _ := e.runState(id); s != "finished" {
		t.Errorf("a refused run is %s", s)
	}
	a.want(200, "POST", path+"&memory=4096", "")
	if got := e.count("SELECT reserved_micros FROM runs WHERE memory_mb = 4096"); got != 10_000+6667 {
		t.Errorf("reserved %d", got)
	}
	if got := e.upstream(0).MaxCharge; got != "0.010001" {
		t.Errorf("upstream got the limit %s", got)
	}
}
