package proxy

import (
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
)

// limited returns the same tenant with another key.
func (c *caller) limited(maxMicros, runMaxMicros int64) *caller {
	c.env.t.Helper()
	n := store.NewKey{AccountID: c.account, Name: "limited", MaxSpendMicros: &maxMicros}
	if runMaxMicros > 0 {
		n.RunMaxMicros = &runMaxMicros
	}
	k, plain, err := store.IssueKey(c.env.ctx, c.env.store.Pool, n)
	if err != nil || k == nil {
		c.env.t.Fatal(err)
	}
	return &caller{env: c.env, account: c.account, keyID: k.ID, key: plain}
}

func (e *env) charges() []string {
	var out []string
	for _, r := range e.fake.Runs() {
		out = append(out, r.MaxCharge)
	}
	return out
}

func TestLimitedKeyOverHTTP(t *testing.T) {
	e := newEnv(t)
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	c := e.caller("Alpha").limited(10_000_000, 4_000_000)
	const start = "/v2/acts/actPublic1/runs"
	c.want(201, "POST", start, `{"n":1}`)
	first := c.want(201, "POST", start+"?maxTotalChargeUsd=100", `{"n":2}`)
	c.want(201, "POST", start+"?maxTotalChargeUsd=1.5", `{"n":3}`)
	c.want(201, "POST", start, `{"n":4}`)
	if got := strings.Join(e.charges(), " "); got != "4 4 1.5 0.5" {
		t.Errorf("maxTotalChargeUsd: %s", got)
	}
	if r := c.want(402, "POST", start, `{"n":5}`); !strings.Contains(r.body, "token-limit-reached") {
		t.Error(r.body)
	}
	// The key can still read and stop its runs, but not spend more on them.
	c.want(200, "GET", "/v2/actor-runs/"+first.id(t), "")
	c.want(200, "POST", "/v2/actor-runs/"+first.id(t)+"/abort", "")
	if len(e.fake.Runs()) != 4 {
		t.Errorf("%d runs", len(e.fake.Runs()))
	}
}

func TestCacheHitNeedsSomethingLeft(t *testing.T) {
	e := newEnv(t)
	all := e.caller("Alpha")
	c := all.limited(10_000_000, 0)
	const sync = "/v2/acts/actPublic1/run-sync-get-dataset-items"
	c.want(201, "POST", sync, `{"q":1}`)
	if r := c.want(201, "POST", sync, `{"q":1}`); r.header.Get(cacheHeader) != cacheHit {
		t.Errorf("%v", r.header)
	}
	if n := e.count("SELECT count(*) FROM runs WHERE api_key_id = $1", c.keyID); n != 1 {
		t.Errorf("the hit was recorded as a run: %d", n)
	}
	if _, err := e.store.Pool.Exec(e.ctx, "UPDATE api_keys SET max_spend_micros = 1 WHERE id = $1", c.keyID); err != nil {
		t.Fatal(err)
	}
	// A hit costs nothing, but finding it takes work.
	c.want(402, "POST", sync, `{"q":1}`)
	c.want(402, "POST", sync, `{"q":2}`)
}

func TestLimitedKeyCannotRestartAnotherKeysRun(t *testing.T) {
	e := newEnv(t)
	all := e.caller("Alpha")
	c := all.limited(1_000_000, 0)
	r := all.want(201, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", "{}")
	before := len(e.fake.Requests())
	c.want(403, "POST", "/v2/actor-runs/"+r.id(t)+"/resurrect", "")
	c.want(403, "POST", "/v2/actor-runs/"+r.id(t)+"/reboot", "")
	if n := len(e.fake.Requests()); n != before {
		t.Errorf("%d requests went upstream", n-before)
	}
}

func TestEndedKeyIsRefused(t *testing.T) {
	e := newEnv(t)
	c := e.caller("Alpha").limited(1_000_000, 0)
	c.want(200, "GET", "/v2/users/me", "")
	if _, err := e.store.Pool.Exec(e.ctx, "UPDATE api_keys SET expires_at = now() WHERE id = $1", c.keyID); err != nil {
		t.Fatal(err)
	}
	c.want(401, "GET", "/v2/users/me", "")
	c.want(401, "POST", "/v2/acts/actPublic1/runs", "{}")
}
