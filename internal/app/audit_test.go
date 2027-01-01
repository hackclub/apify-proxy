package app

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

// Many starts with one token, through both doors at once, stay within it.
func TestParallelStartsShareOneTokenLimit(t *testing.T) {
	e := newEnv(t)
	b := e.operator("owner")
	b.connectOrg("org_child1")
	key := str(b.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":"10","per_run_limit_usd":"4"}`)["key"])
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if i%2 == 0 {
				e.proxy(key, "POST", "/v2/acts/actPublic1/runs", fmt.Sprintf(`{"n":%d}`, i))
			} else {
				e.tool(key, "call-actor", fmt.Sprintf(`{"actor":"example/scraper","input":{"n":%d},"waitSecs":0}`, i))
			}
		})
	}
	wg.Wait()
	var held string
	for _, k := range items(b.json(200, "GET", "/admin/api/tokens", "")) {
		held = str(k["held_usd"])
	}
	if n := len(e.apify.Runs()); n != 3 || held != "10" {
		t.Errorf("%d runs hold %s", n, held)
	}
}

func TestTokenAccountNameIsTaken(t *testing.T) {
	e := newEnv(t)
	e.admin(201, "POST", "/accounts", `{"name":"Child One (tokens)"}`)
	b := e.operator("owner")
	b.connectOrg("org_child1")
	v := b.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":"10"}`)
	if a := b.json(200, "GET", "/admin/api/accounts/"+str(v["account_id"]), ""); a["name"] != "Child One (tokens, org_child1)" {
		t.Errorf("%v", a)
	}
}

func TestCleanUp(t *testing.T) {
	e := newEnv(t)
	id, b := e.signedIn()
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"))
	open, _ := e.signedIn()
	for _, sql := range []string{
		"UPDATE token_requests SET expires_at = now() - interval '8 days' WHERE id <> '" + open + "'",
		"INSERT INTO token_requests (claim_hash, status, name, max_spend_micros, expires_at) VALUES (sha256('a'), 'denied', 'x', 1, now() - interval '1 hour')",
	} {
		if _, err := e.store.Pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	e.stop()
	e.start() // the job runs at once
	e.eventually("the clean-up", func() bool { return e.count("SELECT count(*) FROM token_requests") == 2 })
	if e.count("SELECT count(*) FROM token_requests WHERE id = '"+open+"'") != 1 || e.count("SELECT count(*) FROM hcb_sessions") != 1 || strings.Contains(e.logs.String(), "background job failed") {
		t.Error(e.logs)
	}
}

// What a person decided in the browser is final for the app, and a token that
// the organization cannot use is not made.
func TestSuspendedOrganizationGetsNoTokens(t *testing.T) {
	e := newEnv(t)
	id, b := e.signedIn()
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"))
	e.refused("", "app_decide_request", fmt.Sprintf(`{"request_id":%q,"approve":false}`, id), "decided before")
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE accounts SET status = 'suspended'"); err != nil {
		t.Fatal(err)
	}
	next, c := e.signedIn()
	if r := c.send("POST", "/approve/"+next+"/decide", fmt.Sprintf(approval, "5")); r.status != 400 || !strings.Contains(r.body, "suspended") {
		t.Errorf("%d %s", r.status, r.body)
	}
}

// HCB may be down at any step. Nothing is lost and nothing is approved.
func TestHCBFailsDuringTheApproval(t *testing.T) {
	e := newEnv(t)
	id, b := e.signedIn()
	down := func(on bool) {
		e.hcb.Change(func() {
			e.hcb.Intercept = nil
			if on {
				e.hcb.Intercept = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(503); return true }
			}
		})
	}
	down(true)
	if r := b.send("POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5")); r.status != 400 || !strings.Contains(r.body, "HCB did not answer") {
		t.Errorf("%d %s", r.status, r.body)
	}
	other := str(e.must("", "request_token", `{"max_limit_usd":10}`)["request_id"])
	c := e.browser("owner")
	link := c.send("GET", "/approve/"+other+"/sign-in", "").header.Get("Location")
	if to := c.atHCB(link); to != "/approve/"+other+"?hcb=failed" {
		t.Error(to)
	}
	down(false)
	c.signIn(other)
	// Tokens are refreshed when HCB ends them early.
	e.hcb.ExpireAccess()
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"))
}

// The pages and answers that anybody can see never hold what belongs to others.
func TestPublicAnswersHoldNoSecrets(t *testing.T) {
	e := newEnv(t)
	id, b := e.signedIn()
	code := str(b.json(200, "GET", "/approve/"+id+"/state", "")["code"])
	for _, r := range []reply{
		e.send("GET", "/approve/"+id, "", nil), e.send("GET", "/approve/"+id+"/state", "", nil), e.send("GET", "/approve/assets/app.js", "", nil),
		e.send("GET", "/approve/"+id+"/organizations", "", nil), e.send("GET", "/", "", nil),
		e.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"app_get_request","arguments":{"request_id":"` + id + `"}}}`),
		e.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), e.send("GET", "/approve/"+id+"/../../admin/api/overview", "", nil),
	} {
		for _, s := range []string{code, strings.ReplaceAll(code, "-", ""), "Child One", fakeapify.Token, "client-secret-example", "hcb-access"} {
			if strings.Contains(r.body, s) {
				t.Errorf("%q in %.300s", s, r.body)
			}
		}
	}
}
