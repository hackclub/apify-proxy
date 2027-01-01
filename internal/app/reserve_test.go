package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

// smallKey is a key that may spend little, and whose runs do not end.
func (e *env) smallKey(limit string) string {
	e.t.Helper()
	id, _ := e.account("Alpha", "child-one")
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	return str(e.admin(201, "POST", "/accounts/"+id+"/keys", fmt.Sprintf(`{"name":"small","max_limit_usd":%q}`, limit))["key"])
}

// Upstream enforces a charge limit only for some pricing models. So a limit of
// almost nothing must not let a key open any number of runs.
func TestTinyRunLimitsCannotOpenManyRuns(t *testing.T) {
	for _, memory := range []string{"", "&memory=1024", "&memory=128"} {
		t.Run(memory, func(t *testing.T) {
			e := newEnv(t)
			key := e.smallKey("0.01")
			started, refused := 0, 0
			for n := range 40 {
				r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs?maxTotalChargeUsd=0.000001"+memory, fmt.Sprintf(`{"n":%d}`, n))
				switch r.status {
				case 201:
					started++
				case 402, 429:
					refused++
				default:
					t.Fatalf("%d %s", r.status, r.body)
				}
			}
			if started == 0 || started == 40 || started+refused != 40 {
				t.Errorf("a key of $0.01 opened %d of 40 runs", started)
			}
			for _, r := range e.apify.Runs() {
				if r.MaxCharge != "0.000001" || strings.Count(r.Query, "maxTotalChargeUsd") != 1 {
					t.Errorf("upstream got the limit %q", r.MaxCharge)
				}
			}
		})
	}
}

// The MCP tools and the token list say the same as the API.
func TestToolsAndTokenListKnowTheReserve(t *testing.T) {
	e := newEnv(t, "MAX_OPEN_RUNS_PER_KEY", "2", "RUN_RESERVE_USD_PER_GB_HOUR", "0.24", "WORKER_INTERVAL", "100ms")
	key := e.smallKey("0.01")
	call := func(memory int) string {
		return fmt.Sprintf(`{"actor":"example/scraper","input":{},"noCache":true,"waitSecs":0,"callOptions":{"maxTotalChargeUsd":0.000001,"memory":%d}}`, memory)
	}
	status := func() map[string]any { t.Helper(); return e.must(key, "get_token_status", `{}`) }
	e.refused(key, "call-actor", call(8192), "402") // 30.1 s of 8 GB cost 0.016054
	e.must(key, "call-actor", call(1024))
	if v := status(); v["held_usd"] != "0.002007" || v["too_many_open_runs"] != false || v["status"] != "active" || v["next_run_limit_usd"] != "0.007993" {
		t.Errorf("%v", v)
	}
	e.must(key, "call-actor", call(2048))
	e.refused(key, "call-actor", call(128), "429")
	if v := status(); v["too_many_open_runs"] != true || v["next_run_limit_usd"] != "0" {
		t.Errorf("%v", v)
	}
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE api_keys SET max_spend_micros = 6100 WHERE max_spend_micros IS NOT NULL"); err != nil {
		t.Fatal(err)
	}
	if v := status(); v["status"] != "exhausted" {
		t.Errorf("%v", v)
	}
	if k := items(e.admin(200, "GET", "/tokens", ""))[0]; k["status"] != "exhausted" {
		t.Errorf("%v", k)
	}
}

// A token that could not start anything is no use.
func TestTokenNeedsRoomForTheSmallestRun(t *testing.T) {
	e := newEnv(t, "RUN_RESERVE_USD_PER_GB_HOUR", "100")
	op := e.operator("owner")
	op.signInAdmin()
	for _, limits := range []string{`"max_limit_usd":0.05`, `"max_limit_usd":5,"per_run_limit_usd":0.05`} {
		if v := op.json(400, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1",`+limits+`}`); !strings.Contains(str(v["error"]), "smallest run") {
			t.Errorf("%v", v)
		}
	}
	op.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":5,"per_run_limit_usd":1}`)
}
