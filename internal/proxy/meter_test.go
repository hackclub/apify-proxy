package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
)

func TestChargeLimit(t *testing.T) {
	e := newEnv(t)
	two := int64(2_000_000)
	a := e.caller("Alpha")
	b := e.caller("Beta", func(n *store.NewAccount) { n.RunMaxMicros = &two })
	a.want(201, "POST", runs1, `{"n":1}`)
	a.want(201, "POST", runs1+"?maxTotalChargeUsd=0.75", `{"n":2}`)
	a.want(201, "POST", runs1+"?maxTotalChargeUsd=900", `{"n":3}`)
	b.want(201, "POST", runs1, `{"n":4}`)
	for i, want := range []string{"5", "0.75", "5", "2"} {
		if got := e.upstream(i).MaxCharge; got != want {
			t.Errorf("run %d: limit %s, want %s", i, got, want)
		}
	}
	for _, bad := range []string{"0", "-1", "abc", "NaN", "1e999999999", ""} {
		a.want(400, "POST", runs1+"?maxTotalChargeUsd="+bad, `{}`)
	}
	a.want(400, "POST", runs1+"?maxTotalChargeUsd=1&maxTotalChargeUsd=999", `{}`)
	e.wantRuns(4)
}

func TestSpendLimit(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha", func(n *store.NewAccount) { n.SpendLimitMicros = 5_000_000 })
	rich := e.caller("Rich")
	rich.wantCache("MISS", runs1, `{"cached":1}`)
	a.want(201, "POST", runs1, "{}")
	r := a.want(402, "POST", sync1, `{"n":2}`)
	if !strings.Contains(r.body, "spend-limit-reached") {
		t.Errorf("%s", r.body)
	}
	// A shared result is free, but finding it takes work.
	a.want(402, "POST", runs1, `{"cached":1}`)
	rich.wantCache("HIT", runs1, `{"cached":1}`)
	e.wantRuns(2)
}

func TestResurrectStaysInBudget(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha", func(n *store.NewAccount) { n.SpendLimitMicros = 5_000_000 })
	id := a.want(201, "POST", runs1+"?waitForFinish=5", "{}").id(t)
	e.age(time.Minute)
	a.want(200, "GET", "/v2/actor-runs/"+id, "")
	a.want(200, "POST", "/v2/actor-runs/"+id+"/resurrect?maxTotalChargeUsd=100", "")
	if got := e.upstream(0).MaxCharge; got != "5" {
		t.Errorf("limit %s", got)
	}
	a.want(400, "POST", "/v2/actor-runs/"+id+"/resurrect?maxTotalChargeUsd=x", "")
}

func TestDeletingARunWaitsForItsBill(t *testing.T) {
	e := newEnv(t)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "0.3"} }
	a := e.caller("Alpha")
	id := a.want(201, "POST", runs1+"?waitForFinish=5", "{}").id(t)
	r := a.want(409, "DELETE", "/v2/actor-runs/"+id, "")
	if !strings.Contains(r.body, "run-not-settled") {
		t.Errorf("%s", r.body)
	}
	e.age(48 * time.Hour)
	a.want(200, "GET", "/v2/actor-runs/"+id, "")
	a.want(204, "DELETE", "/v2/actor-runs/"+id, "")
	a.want(404, "GET", "/v2/actor-runs/"+id, "")
	if items := a.want(200, "GET", "/v2/actor-runs", "").items(t); len(items) != 0 {
		t.Errorf("the deleted run is listed: %v", items)
	}
	a.want(404, "GET", "/v2/acts/actPublic1/runs/last", "")
	if n := e.count("SELECT sum(amount_micros)::int FROM ledger_entries"); n != 300_000 {
		t.Errorf("billed %d", n)
	}
}

func TestRevokingAKeyDuringARunKeepsTheBill(t *testing.T) {
	e := newEnv(t)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	a := e.caller("Alpha")
	id := a.want(201, "POST", runs1, "{}").id(t)
	if err := e.store.RevokeAPIKey(e.ctx, a.keyID); err != nil {
		t.Fatal(err)
	}
	a.want(401, "GET", "/v2/actor-runs/"+id, "")
	a.want(401, "POST", runs1, "{}")
	e.fake.Finish(id, "SUCCEEDED", "0.2")
	e.age(48 * time.Hour)
	if _, err := e.h.Runs.CheckDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count("SELECT sum(amount_micros)::int FROM ledger_entries"); n != 200_000 {
		t.Errorf("billed %d", n)
	}
}
