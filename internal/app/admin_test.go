package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

func TestAdminNeedsThePassword(t *testing.T) {
	e := newEnv(t)
	for name, edit := range map[string]func(*http.Request){
		"none":           nil,
		"wrong password": func(r *http.Request) { r.SetBasicAuth("operator", "admin-password-examplf") },
		"wrong user":     func(r *http.Request) { r.SetBasicAuth("admin", password) },
		"empty":          func(r *http.Request) { r.SetBasicAuth("", "") },
		"bearer":         func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+password) },
	} {
		for _, path := range []string{"/admin/", "/admin/app.js", "/admin/api/overview"} {
			if r := e.send("GET", path, "", edit); r.status != 401 || r.header.Get("WWW-Authenticate") == "" {
				t.Errorf("%s %s: %d", name, path, r.status)
			}
		}
	}
}

func TestAdminRefusesCrossSiteRequests(t *testing.T) {
	e := newEnv(t)
	r := e.send("POST", "/admin/api/accounts", `{"name":"X"}`, func(r *http.Request) {
		r.SetBasicAuth("operator", password)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	})
	if r.status != 403 || len(items(e.admin(200, "GET", "/accounts", ""))) != 0 {
		t.Errorf("%d", r.status)
	}
}

func TestAdminPage(t *testing.T) {
	e := newEnv(t)
	auth := func(r *http.Request) { r.SetBasicAuth("operator", password) }
	r := e.send("GET", "/admin/", "", auth)
	csp := r.header.Get("Content-Security-Policy")
	if r.status != 200 || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") || r.header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("%d %q", r.status, csp)
	}
	if strings.Contains(r.body, "<script>") || strings.Contains(r.body, "onclick=") {
		t.Error("inline script")
	}
	js := e.send("GET", "/admin/app.js", "", auth)
	if js.status != 200 || strings.Contains(js.body, "innerHTML") {
		t.Errorf("app.js %d", js.status)
	}
	if r := e.send("GET", "/admin/api/nothing", "", auth); r.status != 404 {
		t.Errorf("%d", r.status)
	}
}

func TestAccountLifecycle(t *testing.T) {
	e := newEnv(t)
	id, key := e.account("Alpha", "child-one")
	e.admin(409, "POST", "/accounts", `{"name":"Alpha"}`)
	for _, bad := range []string{`{}`, `{"name":"  "}`, `{"name":"B","spend_limit_usd":"-1"}`, `{"name":"B","spend_limit_usd":"x"}`, `{"name":"B","run_max_usd":"0"}`,
		`{"name":"B","cache_ttl_seconds":-1}`, `{"name":"B","typo":1}`, `{"name":`, `[]`, `{"name":"B"}{"name":"C"}`} {
		e.admin(400, "POST", "/accounts", bad)
	}
	got := e.admin(200, "PUT", "/accounts/"+id, `{"name":"Alpha Two","spend_limit_usd":"12.5","run_max_usd":"1.5","cache_ttl_seconds":60}`)
	if got["name"] != "Alpha Two" || got["spend_limit_usd"] != "12.5" || got["run_max_usd"] != "1.5" || got["cache_ttl_seconds"] != 60.0 {
		t.Errorf("%v", got)
	}
	if got["hcb_org_id"] != "child-one" {
		t.Errorf("an update without an organization changed it: %v", got)
	}
	e.admin(404, "PUT", "/accounts/00000000-0000-0000-0000-000000000000", `{"name":"B"}`)
	e.admin(404, "GET", "/accounts/not-an-id", "")

	e.admin(200, "POST", "/accounts/"+id+"/suspend", "")
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != 402 {
		t.Errorf("suspended account started a run: %d", r.status)
	}
	e.admin(200, "POST", "/accounts/"+id+"/resume", "")
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != 201 || e.run().MaxCharge != "1.5" {
		t.Errorf("%d", r.status)
	}

	keys := items(e.admin(200, "GET", "/accounts/"+id+"/keys", ""))
	if len(keys) != 1 || strings.Contains(str(keys[0]["hint"]), key) || keys[0]["key"] != nil {
		t.Errorf("%v", keys)
	}
	e.admin(200, "DELETE", "/keys/"+str(keys[0]["id"]), "")
	if r := e.proxy(key, "GET", "/v2/users/me", ""); r.status != 401 {
		t.Errorf("a revoked key works: %d", r.status)
	}
	e.admin(404, "DELETE", "/keys/00000000-0000-0000-0000-000000000000", "")
}

func TestManualLedgerEntries(t *testing.T) {
	e := newEnv(t, "BILLING_ENABLED", "false")
	id, _ := e.account("Alpha", "child-one")
	e.admin(201, "POST", "/accounts/"+id+"/ledger", `{"kind":"charge","amount_usd":"3","note":"setup"}`)
	e.admin(201, "POST", "/accounts/"+id+"/ledger", `{"kind":"credit","amount_usd":"1.25","note":"sorry"}`)
	if got := e.balance(id); got != "1.75" {
		t.Errorf("balance %s", got)
	}
	for _, bad := range []string{`{"kind":"usage","amount_usd":"1","note":"x"}`, `{"kind":"credit","amount_usd":"0","note":"x"}`, `{"kind":"credit","amount_usd":"1"}`} {
		e.admin(400, "POST", "/accounts/"+id+"/ledger", bad)
	}
}

func TestGrantsThroughTheAdmin(t *testing.T) {
	e := newEnv(t)
	id, key := e.account("Alpha", "child-one")
	e.admin(201, "POST", "/accounts/"+id+"/grants", `{"kind":"actor","resource":"shared~private"}`)
	if r := e.proxy(key, "POST", "/v2/acts/shared~private/runs", "{}"); r.status != 201 {
		t.Errorf("%d %s", r.status, r.body)
	}
	g := items(e.admin(200, "GET", "/accounts/"+id+"/grants", ""))
	if len(g) != 1 || g[0]["resource_id"] != "actPrivate1" {
		t.Errorf("%v", g)
	}
	e.admin(200, "DELETE", "/accounts/"+id+"/grants/actor/actPrivate1", "")
	if r := e.proxy(key, "POST", "/v2/acts/shared~private/runs", "{}"); r.status != 404 {
		t.Errorf("%d", r.status)
	}
	e.admin(400, "POST", "/accounts/"+id+"/grants", `{"kind":"dataset","resource":"x"}`)
	e.admin(404, "POST", "/accounts/"+id+"/grants", `{"kind":"task","resource":"missing"}`)
}

func TestUnattributedRunsThroughTheAdmin(t *testing.T) {
	e := newEnv(t, "BILLING_ENABLED", "false")
	id, _ := e.account("Alpha", "child-one")
	mine, other := e.apify.Start("actPublic1", "", "0.5"), e.apify.Start("actPublic1", "", "0.7")
	e.admin(200, "POST", "/reconcile", "")
	if n := len(items(e.admin(200, "GET", "/unattributed", ""))); n != 2 {
		t.Fatalf("%d unattributed", n)
	}
	e.admin(200, "POST", "/unattributed/"+mine+"/assign", `{"account_id":"`+id+`"}`)
	e.admin(200, "POST", "/unattributed/"+other+"/dismiss", "")
	e.admin(404, "POST", "/unattributed/"+other+"/dismiss", "")
	e.eventually("the bill", func() bool { return e.balance(id) == "0.5" })
	if n := len(items(e.admin(200, "GET", "/unattributed", ""))); n != 0 {
		t.Errorf("%d left", n)
	}
}

func TestVanishedRunThroughTheAdmin(t *testing.T) {
	e := newEnv(t, "BILLING_ENABLED", "false", "SETTLE_DELAYS", "1h")
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	id, key := e.account("Alpha", "child-one")
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != 201 {
		t.Fatal(r.body)
	}
	run := e.run().ID
	e.apify.Forget(run)
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE runs SET check_at = now()"); err != nil {
		t.Fatal(err)
	}
	e.eventually("the problem", func() bool { return len(items(e.admin(200, "GET", "/problem-runs", ""))) == 1 })
	e.admin(200, "POST", "/problem-runs/"+run+"/resolve", `{"cost_usd":"0.4"}`)
	if got := e.balance(id); got != "0.4" {
		t.Errorf("balance %s", got)
	}
}

func TestTransfersThroughTheAdmin(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "24h")
	id, _ := e.account("Alpha", "child-one")
	e.connect("/accounts/"+id+"/link", `{}`, "owner")
	e.hcb.Change(func() {
		e.hcb.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/transfers") {
				fakehcb.Fail(w, 403, "not_authorized")
				return true
			}
			return false
		}
	})
	e.admin(201, "POST", "/accounts/"+id+"/ledger", `{"kind":"charge","amount_usd":"3","note":"setup"}`)
	e.admin(200, "POST", "/sweep", "")
	var transfer string
	e.eventually("the refusal", func() bool {
		list := items(e.admin(200, "GET", "/transfers?attention=1", ""))
		if len(list) == 1 {
			transfer = str(list[0]["id"])
		}
		return transfer != ""
	})
	if a := e.admin(200, "GET", "/accounts/"+id, ""); a["status"] != "suspended" {
		t.Errorf("%v", a)
	}
	e.admin(409, "POST", "/transfers/"+transfer+"/resolve", `{"happened":true}`)
	e.hcb.Change(func() { e.hcb.Intercept = nil })
	e.admin(200, "POST", "/transfers/"+transfer+"/retry", "")
	e.admin(200, "POST", "/sweep", "")
	e.eventually("the payment", func() bool { return e.balance(id) == "0" })
	if a := e.admin(200, "GET", "/accounts/"+id, ""); a["status"] != "active" {
		t.Errorf("%v", a)
	}
	conns := items(e.admin(200, "GET", "/connections", ""))
	if len(conns) != 1 || conns[0]["access_token"] != nil {
		t.Fatalf("%v", conns)
	}
	e.admin(200, "DELETE", "/connections/"+str(conns[0]["id"]), "")
}

func TestLinkRequiresCompleteSettings(t *testing.T) {
	e := newEnv(t, "BILLING_ENABLED", "false", "HCB_CLIENT_SECRET", "")
	r := e.send("POST", "/admin/api/connections/link", `{"purpose":"ledger"}`, func(r *http.Request) {
		r.SetBasicAuth("operator", password)
	})
	if r.status != http.StatusConflict {
		t.Errorf("link status = %d, want 409", r.status)
	}
}

func TestOAuthCallbackErrors(t *testing.T) {
	e := newEnv(t)
	for _, q := range []string{"", "?state=forged&code=x", "?error=access_denied&state=%3Cscript%3E"} {
		r := e.send("GET", "/oauth/hcb/callback"+q, "", nil)
		if r.status != 400 || strings.Contains(r.body, "<script>") || r.header.Get("Cache-Control") != "no-store" || r.header.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%q: %+v", q, r)
		}
	}
}
