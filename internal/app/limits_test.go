package app

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

// costs makes every new run cost the same.
func (e *env) costs(usd string) {
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: usd} }
	})
}

// approved gives an agent a token that a person allowed for an organization.
func (e *env) approved(org string, usd int) string {
	e.t.Helper()
	q := e.must("", "request_token", fmt.Sprintf(`{"max_limit_usd":%d}`, usd))
	id, b := str(q["request_id"]), e.browser("owner")
	b.signIn(id)
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(`{"approve":true,"hcb_org_id":%q,"max_limit_usd":%d}`, org, usd))
	return str(e.must("", "check_token_request", fmt.Sprintf(`{"request_id":%q,"claim_token":%q}`, id, q["claim_token"]))["token"])
}

// paid sums what an organization sent to the parent, in cents.
func (e *env) paid(org string) (sum int64) {
	for _, x := range e.hcb.Transfers() {
		if x.From == org && x.To == "org_parent" {
			sum += x.Cents
		}
	}
	return sum
}

// Apify charges $4 for each of three runs of a $10 token. HCB pays $10.
func TestOrganizationPaysNoMoreThanItApproved(t *testing.T) {
	e := newEnv(t)
	e.costs("4")
	key := e.approved("org_child1", 10)
	for i := range 3 {
		e.must(key, "call-actor", fmt.Sprintf(`{"actor":"example/scraper","input":{"n":%d}}`, i))
		e.settled()
	}
	e.eventually("the payment", func() bool { return e.paid("org_child1") == 1000 })
	v := e.must(key, "get_token_status", `{}`)
	if v["spent_usd"] != "12" || v["billed_usd"] != "10" || v["unbilled_usd"] != "2" || v["status"] != "exhausted" {
		t.Errorf("%v", v)
	}
	k := items(e.admin(200, "GET", "/tokens", ""))[0]
	if k["spent_usd"] != "12" || k["unbilled_usd"] != "2" {
		t.Errorf("%v", k)
	}
	l := items(e.admin(200, "GET", "/accounts/"+str(k["account_id"])+"/ledger", ""))
	if n := strings.Count(fmt.Sprint(l), "kind:excess"); n != 1 || !strings.Contains(fmt.Sprint(l), "amount_usd:-2") {
		t.Errorf("%v", l)
	}
	time.Sleep(100 * time.Millisecond)
	if got := e.paid("org_child1"); got != 1000 || e.balance(str(k["account_id"])) != "0" {
		t.Errorf("paid %d", got)
	}
}

func TestExhaustedTokenCannotRestartARun(t *testing.T) {
	for _, op := range []string{"reboot", "metamorph?targetActorId=actPublic2", "resurrect"} {
		t.Run(strings.Split(op, "?")[0], func(t *testing.T) {
			e := newEnv(t)
			e.costs("5")
			key := e.approved("org_child1", 5)
			run := str(e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)["runId"])
			e.settled()
			before := e.reached()
			if r := e.proxy(key, "POST", "/v2/actor-runs/"+run+"/"+op, ""); r.status != 402 {
				t.Errorf("%d %s", r.status, r.body)
			}
			for _, r := range e.apify.Requests()[before:] {
				if r.Method == "POST" && strings.Contains(r.Path, run) {
					t.Errorf("Apify got %s", r.Path)
				}
			}
			// The result is still shared.
			if v := e.must(e.approved("org_child2", 5), "call-actor", `{"actor":"example/scraper","input":{}}`); v["fromCache"] != true {
				t.Errorf("%v", v)
			}
		})
	}
}

// With money left, the same operations work, and the bill stays within it.
func TestTokenRestartsARunWithinItsLimit(t *testing.T) {
	e := newEnv(t)
	e.costs("1")
	key := e.approved("org_child1", 10)
	run := str(e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)["runId"])
	e.settled()
	if r := e.proxy(key, "POST", "/v2/actor-runs/"+run+"/reboot", ""); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if v := e.must(key, "get_token_status", `{}`); v["held_usd"] != "4" || v["remaining_usd"] != "5" {
		t.Errorf("%v", v)
	}
	e.apify.Finish(run, "SUCCEEDED", "14")
	e.proxy(key, "GET", "/v2/actor-runs/"+run, "")
	e.settled()
	if v := e.must(key, "get_token_status", `{}`); v["spent_usd"] != "14" || v["billed_usd"] != "10" {
		t.Errorf("%v", v)
	}
}

// The cost of a run can change long after it was paid, when somebody reads the
// run or starts it again. That belongs to the organization that had the run.
func TestUsageStaysWithTheOrganizationThatHadIt(t *testing.T) {
	for name, c := range map[string]struct {
		first, later, op string
		paid             int64
		balance          string
	}{
		"higher":    {"2", "4", "", 400, "0"},
		"lower":     {"2", "1", "", 200, "-1"},
		"was free":  {"0", "3", "", 300, "0"},
		"restarted": {"2", "4", "/resurrect", 400, "0"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "BILLING_INTERVAL", "1h")
			e.costs(c.first)
			b := e.operator("owner")
			b.signInAdmin()
			id := str(b.json(201, "POST", "/admin/api/accounts", `{"name":"Alpha","hcb_org_id":"org_child1"}`)["id"])
			key := str(b.json(201, "POST", "/admin/api/accounts/"+id+"/keys", `{"name":"k","max_limit_usd":10}`)["key"])
			stays := func(when string) {
				t.Helper()
				for _, org := range []string{"org_child2", ""} {
					v := b.json(409, "PUT", "/admin/api/accounts/"+id, fmt.Sprintf(`{"name":"Alpha","hcb_org_id":%q}`, org))
					if !strings.Contains(str(v["error"]), "Add another account") {
						t.Errorf("%s: %v", when, v)
					}
				}
				if a := b.json(200, "GET", "/admin/api/accounts/"+id, ""); a["hcb_org_id"] != "org_child1" {
					t.Errorf("%s: %v", when, a)
				}
			}
			run := str(e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)["runId"])
			stays("just started")
			e.settled()
			e.eventually("the run list", func() bool {
				return e.count("SELECT count(*) FROM runs, reconcile_cursor WHERE finished_at > covered_until") == 0
			})
			b.json(200, "POST", "/admin/api/sweep", "")
			stays("paid")
			e.apify.SetCost(run, c.later)
			if c.op != "" {
				if r := e.proxy(key, "POST", "/v2/actor-runs/"+run+c.op, ""); r.status != 200 {
					t.Fatalf("%d %s", r.status, r.body)
				}
				stays("restarted")
				e.apify.Finish(run, "SUCCEEDED", c.later)
			}
			e.eventually("the correction", func() bool {
				e.proxy(key, "GET", "/v2/actor-runs/"+run, "")
				return e.count("SELECT count(*) FROM ledger_entries WHERE kind IN ('usage', 'adjustment')") == map[bool]int{true: 1, false: 2}[c.first == "0"]
			})
			e.settled()
			b.json(200, "POST", "/admin/api/sweep", "")
			if one, two := e.paid("org_child1"), e.paid("org_child2"); one != c.paid || two != 0 || e.balance(id) != c.balance {
				t.Errorf("one paid %d, two paid %d, balance %s", one, two, e.balance(id))
			}
			// Everything else can change, and another account can take the other one.
			b.json(200, "PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","spend_limit_usd":"30","hcb_org_id":"org_child1"}`)
			b.json(201, "POST", "/admin/api/accounts", `{"name":"Alpha two","hcb_org_id":"org_child2"}`)
		})
	}
}

// Before the first start nothing can come back.
func TestUnusedAccountCanChangeItsOrganization(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	e.costs("2")
	b := e.operator("owner")
	b.signInAdmin()
	id := str(b.json(201, "POST", "/admin/api/accounts", `{"name":"Alpha","hcb_org_id":"org_child1"}`)["id"])
	key := str(b.json(201, "POST", "/admin/api/accounts/"+id+"/keys", `{"name":"k"}`)["key"])
	for _, org := range []string{"org_child2", "", "org_child1", "org_child2"} {
		if a := b.json(200, "PUT", "/admin/api/accounts/"+id, fmt.Sprintf(`{"name":"Alpha","hcb_org_id":%q}`, org)); a["hcb_org_id"] != org {
			t.Errorf("%q: %v", org, a)
		}
	}
	e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)
	e.settled()
	b.json(200, "POST", "/admin/api/sweep", "")
	if e.paid("org_child1") != 0 || e.paid("org_child2") != 200 {
		t.Errorf("%+v", e.hcb.Transfers())
	}
}

// The limits can change while a request waits for the account. What counts is
// what they are once it has the lock.
func TestLimitsAreReadUnderTheLock(t *testing.T) {
	const lower, higher, ended = "UPDATE accounts SET run_max_micros = 2000000", "UPDATE accounts SET run_max_micros = 6000000", "UPDATE api_keys SET revoked_at = now()"
	for _, c := range []struct {
		op, before, change string
		status             int
		charge             string // the limit that goes to Apify
	}{
		{"reboot", "", lower, 402, ""},
		{"metamorph?targetActorId=actPublic2", "", lower, 402, ""},
		{"resurrect", "", lower, 200, "3"}, // it cost 1 and may cost 2 more
		{"start", "", lower, 201, "2"},
		{"reboot", lower, higher, 200, ""},
		{"metamorph?targetActorId=actPublic2", lower, higher, 200, ""},
		{"resurrect", lower, higher, 200, "7"},
		{"start", lower, higher, 201, "2"}, // what the request was read as stays the most
		{"reboot", "", ended, 402, ""},
		{"resurrect", "", ended, 402, ""},
		{"start", "", ended, 402, ""},
	} {
		t.Run(c.op+" "+c.before+" "+c.change, func(t *testing.T) {
			e := newEnv(t, "BILLING_INTERVAL", "1h")
			key := e.approved("org_child1", 20)
			e.costs("1")
			run := str(e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)["runId"])
			e.settled()
			exec := func(tx pgx.Tx, sql string) error { _, err := tx.Exec(t.Context(), sql); return err }
			if c.before != "" {
				if err := e.store.InTx(t.Context(), func(tx pgx.Tx) error { return exec(tx, c.before) }); err != nil {
					t.Fatal(err)
				}
			}
			posts := func() (n int, last string) {
				for _, r := range e.apify.Requests() {
					if r.Method == "POST" {
						n, last = n+1, r.Query
					}
				}
				return n, last
			}
			sent, _ := posts()
			done := make(chan reply, 1)
			err := e.store.InTx(t.Context(), func(tx pgx.Tx) error {
				if err := exec(tx, "SELECT FROM accounts WHERE token_org_id IS NOT NULL FOR UPDATE"); err != nil {
					return err
				}
				path, body := "/v2/actor-runs/"+run+"/"+c.op, ""
				if c.op == "start" {
					path, body = "/v2/acts/actPublic1/runs", `{"n":2}`
				}
				go func() { done <- e.proxy(key, "POST", path, body) }()
				e.eventually("the request waits", func() bool {
					return e.count("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FOR NO KEY UPDATE%'") > 0
				})
				return exec(tx, c.change)
			})
			if err != nil {
				t.Fatal(err)
			}
			r := <-done
			if r.status != c.status && (c.change != ended || r.status/100 != 4) {
				t.Fatalf("%d %s, want %d", r.status, r.body, c.status)
			}
			if r.status/100 == 4 {
				if n, _ := posts(); n != sent {
					t.Errorf("%d requests were sent", n-sent)
				}
				if n := e.count("SELECT count(*) FROM runs r JOIN cache_entries c ON c.run_id = r.id WHERE r.state = 'finished' AND c.state <> 'dead'"); n != 1 || e.count("SELECT count(*) FROM runs") != 1 {
					t.Error("the refusal changed the run or its sharing")
				}
				return
			}
			n, last := posts()
			if q, err := url.ParseQuery(last); err != nil || n == sent || q.Get("maxTotalChargeUsd") != c.charge {
				t.Errorf("%d requests were sent, the last with %q, want the limit %q", n-sent, last, c.charge)
			}
		})
	}
}

// An account from before the picker can have debts and no organization yet.
func TestAccountWithoutAnOrganizationCanGetOne(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	e.costs("3")
	id := str(e.admin(201, "POST", "/accounts", `{"name":"Alpha"}`)["id"])
	key := str(e.admin(201, "POST", "/accounts/"+id+"/keys", `{"name":"k"}`)["key"])
	e.proxy(key, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", "{}")
	e.settled()
	b := e.operator("owner")
	b.signInAdmin()
	b.json(200, "PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","hcb_org_id":"org_child1"}`)
	b.json(200, "POST", "/admin/api/sweep", "")
	if e.paid("org_child1") != 300 {
		t.Errorf("%+v", e.hcb.Transfers())
	}
	// The slug of old accounts means the same organization.
	old, _ := e.account("Beta", "child-two")
	b.json(201, "POST", "/admin/api/accounts/"+old+"/ledger", `{"kind":"charge","amount_usd":"3","note":"setup"}`)
	if a := b.json(200, "PUT", "/admin/api/accounts/"+old, `{"name":"Beta","hcb_org_id":"org_child2"}`); a["hcb_org_id"] != "org_child2" || a["linked"] != true {
		t.Errorf("%v", a)
	}
}

// Starts and a change of the organization at once: each run is paid by the
// organization that the account had when it started.
func TestPayerChangeWaitsForStarts(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	e.costs("1")
	b := e.operator("owner")
	b.signInAdmin()
	id := str(b.json(201, "POST", "/admin/api/accounts", `{"name":"Alpha","hcb_org_id":"org_child1"}`)["id"])
	key := str(b.json(201, "POST", "/admin/api/accounts/"+id+"/keys", `{"name":"k"}`)["key"])
	var wg sync.WaitGroup
	var changed reply
	for i := range 6 {
		wg.Go(func() { e.proxy(key, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", fmt.Sprintf(`{"n":%d}`, i)) })
	}
	wg.Go(func() {
		changed = b.send("PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","hcb_org_id":"org_child2"}`)
	})
	wg.Wait()
	e.settled()
	b.json(200, "POST", "/admin/api/sweep", "")
	want := "org_child1"
	if changed.status == 200 {
		want = "org_child2" // nothing had started yet
	}
	if e.paid(want) != 600 || e.paid("org_child1")+e.paid("org_child2") != 600 {
		t.Errorf("%d: %+v", changed.status, e.hcb.Transfers())
	}
}

// Having been connected once is not enough to pay for something new.
func TestPayerIsCheckedLive(t *testing.T) {
	e := newEnv(t)
	e.hcb.AddOrg(fakehcb.Org{ID: "org_demo", Slug: "demo", Name: "Playground Example", Playground: true}, "service", fakehcb.Manager)
	e.hcb.AddOrg(fakehcb.Org{ID: "org_ice", Slug: "ice", Name: "Frozen Example", Frozen: true}, "service", fakehcb.Manager)
	e.hcb.SetRole("service", "org_child1", fakehcb.Reader)
	e.connect("/connections/link", `{"purpose":"service"}`, "service")
	b := e.operator("service")
	choices := func() string {
		t.Helper()
		out := []string{}
		for _, o := range items(map[string]any{"items": b.json(200, "GET", "/admin/api/hcb", "")["choices"]}) {
			out = append(out, str(o["id"]))
		}
		return strings.Join(out, " ")
	}
	try := func(org string, signedOut bool) {
		t.Helper()
		want := 400
		if signedOut {
			want = 409
		}
		b.json(want, "POST", "/admin/api/tokens", fmt.Sprintf(`{"hcb_org_id":%q,"max_limit_usd":10}`, org))
		b.json(want, "POST", "/admin/api/accounts", fmt.Sprintf(`{"name":"X","hcb_org_id":%q}`, org))
	}
	if got := choices(); got != "" {
		t.Errorf("choices without a sign-in: %s", got)
	}
	for _, org := range []string{"org_parent", "org_child1", "org_child2", "org_demo", "org_ice"} {
		try(org, true)
	}
	b.signInAdmin()
	if got := choices(); got != "org_child2" {
		t.Errorf("choices: %s", got)
	}
	for _, org := range []string{"org_parent", "org_child1", "org_demo", "org_ice"} {
		try(org, false)
	}
	token := str(b.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child2","max_limit_usd":10}`)["key"])
	// A role can end between the look at the list and the click.
	e.hcb.SetRole("service", "org_child2", fakehcb.Reader)
	e.hcb.Change(func() { e.hcb.Admins = map[string]bool{"service": true} })
	try("org_child2", false)
	if got := choices(); got != "" {
		t.Errorf("choices: %s", got)
	}
	e.hcb.SetRole("service", "org_child2", fakehcb.Manager)
	// HCB is down: no choice, and the page still loads.
	e.hcb.Change(func() {
		e.hcb.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/user/organizations") {
				w.WriteHeader(503)
				return true
			}
			return false
		}
	})
	if v := b.json(200, "GET", "/admin/api/hcb", ""); len(v["choices"].([]any)) != 0 || v["error"] == "" {
		t.Errorf("%v", v)
	}
	try("org_child2", false)
	e.hcb.Change(func() { e.hcb.Intercept = nil })
	// What was chosen goes on paying after the sign-out.
	b.json(200, "DELETE", "/admin/api/hcb/session", "")
	e.costs("2")
	e.must(token, "call-actor", `{"actor":"example/scraper","input":{}}`)
	e.eventually("the payment", func() bool { return e.paid("org_child2") == 200 })
	if got := choices(); got != "" {
		t.Errorf("choices after the sign-out: %s", got)
	}
	try("org_child2", true)
}

// The operator picks an organization that only somebody without the right to
// pay had connected. From then on the operator's own sign-in pays.
func TestStaleConnectionIsReplaced(t *testing.T) {
	e := newEnv(t)
	e.hcb.AddOrg(fakehcb.Org{ID: "org_team", Slug: "team", Name: "Team Example"}, "owner", fakehcb.Manager)
	e.hcb.AddOrg(fakehcb.Org{ID: "org_team2", Slug: "team2", Name: "Team Two Example"}, "service", fakehcb.Manager)
	first := e.operator("owner")
	first.connectOrg("org_child1")
	first.json(200, "DELETE", "/admin/api/hcb/session", "")
	e.hcb.SetRole("owner", "org_child1", fakehcb.Reader)
	second := e.operator("service")
	second.signInAdmin()
	key := str(second.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":10}`)["key"])
	e.costs("2")
	e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)
	e.eventually("the payment", func() bool { return e.paid("org_child1") == 200 })
}

// Two agents with tokens of one organization see nothing of each other.
func TestTokensOfOneOrganizationAreApart(t *testing.T) {
	e := newEnv(t)
	e.apify.Change(func() {
		e.apify.Plan = func(_ string, body []byte) fakeapify.Outcome {
			word := "first-output-example"
			if strings.Contains(string(body), "second") {
				word = "second-output-example"
			}
			return fakeapify.Outcome{Cost: "1", Items: fmt.Sprintf(`[{"v":%q}]`, word), Output: fmt.Sprintf(`{"v":%q}`, word)}
		}
	})
	keys := []string{e.approved("org_child1", 10), e.approved("org_child1", 10)}
	var runs [2]map[string]any
	for i, word := range []string{"first", "second"} {
		runs[i] = e.must(keys[i], "call-actor", fmt.Sprintf(`{"actor":"example/scraper","input":{"q":%q}}`, word))
		if r := e.proxy(keys[i], "POST", "/v2/datasets?name="+word+"-set", ""); r.status != 201 {
			t.Fatalf("%d %s", r.status, r.body)
		}
	}
	for i, key := range keys {
		mine, other := runs[i], runs[1-i]
		own, foreign := []string{"first", "second"}[i], []string{"first", "second"}[1-i]
		for name, args := range map[string]string{
			"get-actor-run": `{"runId":"RUN","waitSecs":0}`, "get-actor-run-log": `{"runId":"RUN"}`, "get-dataset": `{"datasetId":"SET"}`, "get-dataset-items": `{"datasetId":"SET"}`,
			"get-key-value-store": `{"keyValueStoreId":"STORE"}`, "get-key-value-store-keys": `{"keyValueStoreId":"STORE"}`, "get-key-value-store-record": `{"keyValueStoreId":"STORE","recordKey":"OUTPUT"}`,
			"abort-actor-run": `{"runId":"RUN"}`,
		} {
			fill := func(r map[string]any) string {
				return strings.NewReplacer("RUN", str(r["runId"]), "SET", str(r["defaultDatasetId"]), "STORE", str(r["defaultKeyValueStoreId"])).Replace(args)
			}
			if name == "abort-actor-run" {
				// Its own run may not be touched: that would end the sharing below.
			} else if v := fmt.Sprint(e.must(key, name, fill(mine))); strings.Contains(v, foreign+"-output") {
				t.Errorf("%s: %s", name, v)
			}
			e.refused(key, name, fill(other), "not found")
		}
		if v := e.must(key, "get-actor-run-list", `{}`); v["total"] != 1.0 || strings.Contains(fmt.Sprint(v), str(other["runId"])) {
			t.Errorf("%v", v)
		}
		if v := fmt.Sprint(e.must(key, "get-dataset-list", `{}`)); !strings.Contains(v, own+"-set") || strings.Contains(v, foreign+"-set") {
			t.Errorf("%s", v)
		}
		for _, c := range []string{"DELETE /v2/actor-runs/RUN", "POST /v2/actor-runs/RUN/abort", "POST /v2/actor-runs/RUN/resurrect", "POST /v2/actor-runs/RUN/reboot", "GET /v2/logs/RUN", "GET /v2/actor-runs/RUN/log",
			"POST /v2/datasets/SET/items", "GET /v2/datasets/SET/items", "PUT /v2/datasets/SET", "DELETE /v2/datasets/SET", "PUT /v2/key-value-stores/STORE/records/OUTPUT", "DELETE /v2/key-value-stores/STORE"} {
			method, path, _ := strings.Cut(c, " ")
			path = strings.NewReplacer("RUN", str(other["runId"]), "SET", str(other["defaultDatasetId"]), "STORE", str(other["defaultKeyValueStoreId"])).Replace(path)
			if r := e.proxy(key, method, path, "[]"); r.status != 404 && r.status != 403 {
				t.Errorf("%s: %d %s", c, r.status, r.body)
			}
		}
		if r := e.proxy(key, "GET", "/v2/acts/actPublic1/runs/last", ""); !strings.Contains(r.body, str(mine["runId"])) {
			t.Errorf("%s", r.body)
		}
	}
	// An equal input is shared as between accounts: to read, and nothing else.
	hit := e.must(keys[1], "call-actor", `{"actor":"example/scraper","input":{"q":"first"}}`)
	if hit["fromCache"] != true || hit["runId"] != runs[0]["runId"] {
		t.Fatalf("%v", hit)
	}
	e.must(keys[1], "get-dataset-items", fmt.Sprintf(`{"datasetId":%q}`, hit["defaultDatasetId"]))
	for _, path := range []string{"/abort", "/resurrect", "/reboot"} {
		if r := e.proxy(keys[1], "POST", "/v2/actor-runs/"+str(hit["runId"])+path, ""); r.status != 403 && r.status != 404 {
			t.Errorf("%s: %d %s", path, r.status, r.body)
		}
	}
	// One organization, one monthly budget, one bill, one line for the operator.
	e.settled()
	e.eventually("the payment", func() bool { return e.paid("org_child1") == 200 })
	accounts := items(e.admin(200, "GET", "/accounts", ""))
	if len(accounts) != 1 || accounts[0]["runs"] != 2.0 || accounts[0]["month_spend_usd"] != "2" || accounts[0]["cache_hits"] != 1.0 || accounts[0]["saved_usd"] != "1" {
		t.Errorf("%v", accounts)
	}
	id := str(accounts[0]["id"])
	if n := len(items(e.admin(200, "GET", "/accounts/"+id+"/runs", ""))); n != 2 {
		t.Errorf("%d runs", n)
	}
	if n := len(items(e.admin(200, "GET", "/accounts/"+id+"/keys", ""))); n != 2 {
		t.Errorf("%d keys", n)
	}
	// A key that the operator adds to this account is a one-off token too.
	third := str(e.admin(201, "POST", "/accounts/"+id+"/keys", `{"name":"third","max_limit_usd":1}`)["key"])
	if v := e.must(third, "get-actor-run-list", `{}`); v["total"] != 0.0 {
		t.Errorf("%v", v)
	}
	// What the operator grants to the account works for all its tokens.
	e.admin(201, "POST", "/accounts/"+id+"/grants", `{"kind":"actor","resource":"shared~private"}`)
	for _, key := range append(keys, third) {
		if r := e.proxy(key, "GET", "/v2/acts/shared~private", ""); r.status != 200 {
			t.Errorf("%d %s", r.status, r.body)
		}
	}
}

// A person and an operator see what the month has left before they decide, and
// the token says so later.
func TestMonthlyBudgetIsShown(t *testing.T) {
	e := newEnv(t)
	e.costs("5")
	id, b := e.signedIn()
	budget := func() map[string]any {
		t.Helper()
		for _, o := range items(b.json(200, "GET", "/approve/"+id+"/organizations", "")) {
			if o["id"] == "org_child1" {
				return o["budget"].(map[string]any)
			}
		}
		return nil
	}
	if v := budget(); v["monthly_limit_usd"] != "50" || v["monthly_available_usd"] != "50" || v["run_limit_usd"] != "5" || v["suspended"] != false || v["monthly_resets_at"] == nil {
		t.Errorf("%v", v)
	}
	keys := []string{}
	for range 5 {
		keys = append(keys, e.approved("org_child1", 10))
	}
	last := e.approved("org_child1", 10) // nothing is spent yet, so this is fine
	for i := range 9 {
		e.must(keys[i/2], "call-actor", fmt.Sprintf(`{"actor":"example/scraper","input":{"n":%d}}`, i))
		e.settled()
	}
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	if r := e.proxy(last, "POST", "/v2/acts/actPublic1/runs?maxTotalChargeUsd=3", `{"hold":1}`); r.status != 201 {
		t.Fatal(r.body)
	}
	if v := budget(); v["monthly_available_usd"] != "2" {
		t.Errorf("the hold is not counted: %v", v)
	}
	if v := e.must(last, "get_token_status", `{}`); v["status"] != "active" || v["remaining_usd"] != "7" || v["monthly_available_usd"] != "2" || v["next_run_limit_usd"] != "2" || v["per_run_limit_usd"] != "5" || v["monthly_limit_usd"] != "50" {
		t.Errorf("%v", v)
	}
	if r := e.proxy(last, "POST", "/v2/acts/actPublic1/runs", `{"hold":2}`); r.status != 201 {
		t.Fatal(r.body)
	}
	v := e.must(last, "get_token_status", `{}`)
	if v["status"] != "monthly_limit_reached" || v["remaining_usd"] != "5" || v["monthly_available_usd"] != "0" || v["next_run_limit_usd"] != "0" {
		t.Errorf("%v", v)
	}
	// Clients check the answer against the published schema.
	for _, d := range items(map[string]any{"items": dig(e.rpc("", "tools/list", "{}"), "result", "tools")}) {
		if enum, _ := dig(d, "outputSchema", "properties", "status", "enum").([]any); d["name"] == "get_token_status" && !slices.Contains(enum, v["status"]) {
			t.Errorf("the schema of get_token_status has no %v: %v", v["status"], enum)
		}
	}
	if k := items(e.admin(200, "GET", "/tokens", ""))[0]; k["status"] != "monthly_limit_reached" {
		t.Errorf("%v", k)
	}
	e.refused(last, "call-actor", `{"actor":"example/scraper","input":{"n":99}}`, "402")
	// A token that could not start anything is not made, by nobody.
	if r := b.send("POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "10")); r.status != 400 || !strings.Contains(r.body, "no room left") || !strings.Contains(r.body, "$50") {
		t.Errorf("%d %s", r.status, r.body)
	}
	op := e.operator("owner")
	op.signInAdmin()
	if v := op.json(400, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":10}`); !strings.Contains(str(v["error"]), "no room left") {
		t.Errorf("%v", v)
	}
	if got := e.count("SELECT spend_limit_micros FROM accounts WHERE token_org_id IS NOT NULL"); got != 50_000_000 {
		t.Errorf("the monthly limit is %d", got)
	}
	// Raised on purpose, both work again.
	op.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":10,"monthly_limit_usd":60}`)
	if v := budget(); v["monthly_limit_usd"] != "60" || v["monthly_available_usd"] != "10" {
		t.Errorf("%v", v)
	}
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "10"))
}
