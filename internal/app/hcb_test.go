package app

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

// operator is an admin's browser.
func (e *env) operator(user string) *browser {
	b := e.browser(user)
	b.admin = true
	return b
}

func (b *browser) connectOrg(id string) {
	b.e.t.Helper()
	b.signInAdmin()
	b.json(200, "POST", "/admin/api/hcb/organizations", fmt.Sprintf(`{"hcb_org_id":%q}`, id))
}

func (b *browser) signInAdmin() {
	b.e.t.Helper()
	page := str(b.json(200, "POST", "/admin/api/hcb/sign-in", "")["url"])
	if to := b.atHCB(page); to != "/admin/?hcb=connected" {
		b.e.t.Fatal(to)
	}
}

func TestOperatorPicksAnOrganization(t *testing.T) {
	e := newEnv(t)
	e.hcb.AddOrg(fakehcb.Org{ID: "org_ice", Slug: "ice", Name: "Frozen Example", Frozen: true}, "owner", fakehcb.Manager)
	b := e.operator("owner")
	if v := b.json(200, "GET", "/admin/api/hcb", ""); v["configured"] != true || v["signed_in"] != false || fmt.Sprint(v["organizations"]) != "[]" {
		t.Errorf("%v", v)
	}
	b.json(409, "GET", "/admin/api/hcb/organizations", "")
	b.json(409, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_child1"}`)
	// Nobody can name an organization without signing in.
	for _, org := range []string{"org_child1", "child-one", "anything"} {
		b.json(409, "POST", "/admin/api/accounts", fmt.Sprintf(`{"name":"X","hcb_org_id":%q}`, org))
		b.json(409, "POST", "/admin/api/tokens", fmt.Sprintf(`{"hcb_org_id":%q,"max_limit_usd":"10"}`, org))
	}

	page := str(b.json(200, "POST", "/admin/api/hcb/sign-in", "")["url"])
	if !strings.Contains(page, "code_challenge=") || strings.Contains(page, "ledgers") {
		t.Error(page)
	}
	if to := b.atHCB(page); to != "/admin/?hcb=connected" {
		t.Fatal(to)
	}
	list := items(b.json(200, "GET", "/admin/api/hcb/organizations", ""))
	if len(list) != 3 || list[0]["problem"] != "" || list[2]["problem"] == "" {
		t.Errorf("%v", list)
	}
	b.json(400, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_ice"}`)
	b.json(400, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_parent"}`)
	if n := len(items(b.json(200, "GET", "/admin/api/connections", ""))); n != 0 {
		t.Errorf("a sign-in shows up as %d connections", n)
	}
	b.json(200, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_child1"}`)
	b.json(200, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_child1"}`) // twice is fine
	b.json(200, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_child2"}`)

	a := b.json(201, "POST", "/admin/api/accounts", `{"name":"Alpha","hcb_org_id":"org_child1","spend_limit_usd":"20"}`)
	id := str(a["id"])
	if a["linked"] != true || a["hcb_org_id"] != "org_child1" {
		t.Errorf("%v", a)
	}
	// Signing out keeps the choice, and so does an edit that leaves it alone.
	signedIn := maps.Clone(b.cookies)
	b.json(200, "DELETE", "/admin/api/hcb/session", "")
	if b.cookies["__Host-hcb-admin"] != "" {
		t.Errorf("%v", b.cookies)
	}
	if a = b.json(200, "PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","spend_limit_usd":"30"}`); a["linked"] != true || a["hcb_org_id"] != "org_child1" {
		t.Errorf("%v", a)
	}
	// Another choice takes another sign-in. The old cookie is worth nothing.
	b.json(409, "PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","hcb_org_id":"org_child2"}`)
	b.cookies = signedIn
	b.json(409, "PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","hcb_org_id":"org_child2"}`)
	b.signInAdmin()
	if a = b.json(200, "PUT", "/admin/api/accounts/"+id, `{"name":"Alpha","hcb_org_id":"org_child2"}`); a["linked"] != true || a["hcb_org_id"] != "org_child2" {
		t.Errorf("%v", a)
	}
	b.json(201, "POST", "/admin/api/accounts/"+id+"/ledger", `{"kind":"charge","amount_usd":"3","note":"setup"}`)
	e.eventually("the payment", func() bool { return len(e.hcb.Transfers()) == 1 && e.balance(id) == "0" })
	if x := e.hcb.Transfers()[0]; x.From != "org_child2" {
		t.Errorf("%+v", x)
	}
}

func TestOldAccountsKeepTheirOrganization(t *testing.T) {
	e := newEnv(t)
	id, _ := e.account("Alpha", "child-one")
	a := e.admin(200, "PUT", "/accounts/"+id, `{"name":"Alpha Two","hcb_org_id":"child-one"}`)
	if a["hcb_org_id"] != "child-one" || a["linked"] != false {
		t.Errorf("%v", a)
	}
	e.operator("owner").connectOrg("org_child1")
	if a := e.admin(200, "GET", "/accounts/"+id, ""); a["linked"] != true {
		t.Errorf("the slug does not match: %v", a)
	}
	if a := e.admin(200, "PUT", "/accounts/"+id, `{"name":"Alpha Two","hcb_org_id":""}`); a["hcb_org_id"] != "" {
		t.Errorf("%v", a)
	}
}

func TestOneOffToken(t *testing.T) {
	e := newEnv(t)
	b := e.operator("owner")
	b.connectOrg("org_child1")
	v := b.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","name":"demo","max_limit_usd":"10","per_run_limit_usd":"4","expires_in_hours":"24"}`)
	key := str(v["key"])
	if v["organization"] != "Child One" || v["account_limit_raised_to_usd"] != nil || !strings.HasPrefix(key, "apx_") {
		t.Errorf("%v", v)
	}
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "2.35"} }
	})
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", "{}"); r.status != 201 || e.run().MaxCharge != "4" {
		t.Errorf("%d %s", r.status, r.body)
	}
	e.settled()
	list := items(b.json(200, "GET", "/admin/api/tokens", ""))
	if len(list) != 1 || list[0]["spent_usd"] != "2.35" || list[0]["max_spend_usd"] != "10" || list[0]["left_usd"] != "7.65" || list[0]["held_usd"] != "0" || list[0]["status"] != "active" || list[0]["key_hash"] != nil {
		t.Errorf("%v", list)
	}
	if strings.Contains(fmt.Sprint(list), key) {
		t.Error("the key is shown again")
	}
	// A second token shares the account and its monthly limit. That grows only
	// when the operator says so.
	if v := b.json(400, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":75}`); !strings.Contains(str(v["error"]), "$50 a month") {
		t.Errorf("%v", v)
	}
	b.json(400, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":75,"monthly_limit_usd":"60"}`)
	b.json(400, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":10,"monthly_limit_usd":"20"}`) // that would lower it
	if got := e.count("SELECT spend_limit_micros FROM accounts WHERE token_org_id IS NOT NULL"); got != 50_000_000 {
		t.Errorf("the monthly limit is %d", got)
	}
	w := b.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":75,"monthly_limit_usd":75}`)
	if w["account_id"] != v["account_id"] || w["account_limit_raised_to_usd"] != "75" || w["name"] != "One-off token" {
		t.Errorf("%v", w)
	}
	account := str(v["account_id"])
	if a := b.json(200, "GET", "/admin/api/accounts/"+account, ""); a["holds_tokens"] != true || a["name"] != "Child One (tokens)" || a["spend_limit_usd"] != "75" {
		t.Errorf("%v", a)
	}
	b.json(200, "POST", "/admin/api/hcb/organizations", `{"hcb_org_id":"org_child2"}`)
	b.json(400, "PUT", "/admin/api/accounts/"+account, `{"name":"x","hcb_org_id":"org_child2"}`)
	for _, bad := range []string{`{"max_limit_usd":"10"}`, `{"hcb_org_id":"org_child1"}`, `{"hcb_org_id":"org_child1","max_limit_usd":"0"}`, `{"hcb_org_id":"org_child1","max_limit_usd":"10","per_run_limit_usd":"11"}`,
		`{"hcb_org_id":"org_child1","max_limit_usd":"10","per_run_limit_usd":"6"}`, `{"hcb_org_id":"org_child1","max_limit_usd":"10","expires_in_hours":"0"}`} {
		b.json(400, "POST", "/admin/api/tokens", bad)
	}
	b.json(200, "DELETE", "/admin/api/keys/"+str(list[0]["id"]), "")
	if r := e.proxy(key, "GET", "/v2/users/me", ""); r.status != 401 {
		t.Errorf("%d", r.status)
	}
	b.json(200, "POST", "/admin/api/accounts/"+account+"/suspend", "")
	b.json(400, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":"10"}`)
}

func TestKeyLimitsUnderAnAccount(t *testing.T) {
	e := newEnv(t)
	id, _ := e.account("Alpha", "child-one")
	e.admin(201, "POST", "/accounts/"+id+"/keys", `{"name":"ten","max_limit_usd":"10","expires_in_hours":1}`)
	for _, bad := range []string{`{"name":"x","max_limit_usd":"no"}`, `{"name":"x","max_limit_usd":"1","per_run_limit_usd":"2"}`, `{"name":"x","max_spend":"1"}`} {
		e.admin(400, "POST", "/accounts/"+id+"/keys", bad)
	}
	keys := items(e.admin(200, "GET", "/accounts/"+id+"/keys", ""))
	if len(keys) != 2 || keys[0]["max_spend_usd"] != "10" || keys[0]["expires_at"] == nil || keys[1]["max_spend_usd"] != nil || keys[1]["left_usd"] != nil || keys[1]["status"] != "active" {
		t.Errorf("%v", keys)
	}
}

func TestPickerWithoutSettings(t *testing.T) {
	e := newEnv(t, "BILLING_ENABLED", "false", "HCB_CLIENT_ID", "", "HCB_CLIENT_SECRET", "", "HCB_PARENT_ORG_ID", "")
	if v := e.admin(200, "GET", "/hcb", ""); v["configured"] != false {
		t.Errorf("%v", v)
	}
	if v := e.admin(409, "POST", "/hcb/sign-in", ""); !strings.Contains(str(v["error"]), "HCB_CLIENT_ID") {
		t.Errorf("%v", v)
	}
	// Accounts without an organization work as before.
	e.admin(201, "POST", "/accounts", `{"name":"Alpha"}`)
}

func TestExpiredConnectionIsShown(t *testing.T) {
	e := newEnv(t)
	b := e.operator("owner")
	b.connectOrg("org_child1")
	e.hcb.RevokeAll()
	if r := b.send("GET", "/admin/api/hcb/organizations", ""); r.status != 409 {
		t.Errorf("%d %s", r.status, r.body)
	}
	v := b.json(200, "GET", "/admin/api/hcb", "")
	if got := items(map[string]any{"items": v["organizations"]}); len(got) != 1 || got[0]["status"] != "invalid" {
		t.Errorf("%v", v)
	}
	b.json(409, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":"10"}`)
	b.connectOrg("org_child1")
	b.json(201, "POST", "/admin/api/tokens", `{"hcb_org_id":"org_child1","max_limit_usd":"10"}`)
}
