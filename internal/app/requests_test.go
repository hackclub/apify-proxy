package app

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

// browser is a person's browser: it keeps the cookies of the service.
type browser struct {
	e       *env
	user    string // at HCB
	cookies map[string]string
	admin   bool
}

func (e *env) browser(user string) *browser {
	return &browser{e: e, user: user, cookies: map[string]string{}}
}

func (b *browser) send(method, path, body string) reply {
	b.e.t.Helper()
	req, err := http.NewRequest(method, b.e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		b.e.t.Fatal(err)
	}
	for k, v := range b.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	if b.admin {
		req.SetBasicAuth("operator", password)
	}
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil || resp == nil {
		b.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, k := range resp.Cookies() {
		if !k.HttpOnly || !k.Secure || k.SameSite != http.SameSiteLaxMode || !strings.HasPrefix(k.Name, "__Host-") {
			b.e.t.Errorf("weak cookie %+v", k)
		}
		if b.cookies[k.Name] = k.Value; k.MaxAge < 0 {
			delete(b.cookies, k.Name)
		}
	}
	var sb strings.Builder
	if _, err := fmt.Fprint(&sb, readAll(b.e.t, resp)); err != nil {
		b.e.t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, sb.String()}
}

func readAll(t *testing.T, r *http.Response) string {
	t.Helper()
	var sb strings.Builder
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return sb.String()
		}
	}
}

func (b *browser) json(status int, method, path, body string) map[string]any {
	b.e.t.Helper()
	r := b.send(method, path, body)
	if r.status != status {
		b.e.t.Fatalf("%s %s = %d %s, want %d", method, path, r.status, r.body, status)
	}
	return object(b.e.t, r.body)
}

func object(t *testing.T, s string) map[string]any {
	t.Helper()
	out := map[string]any{}
	if strings.HasPrefix(s, "[") {
		s = `{"items":` + s + `}`
	}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return out
}

// atHCB approves at HCB and comes back. It returns where the browser ends up.
func (b *browser) atHCB(page string) string {
	b.e.t.Helper()
	u, err := url.Parse(b.e.hcb.Authorize(page, b.user))
	if err != nil || u == nil || u.Path != "/oauth/hcb/callback" {
		b.e.t.Fatalf("%v %v", u, err)
	}
	r := b.send("GET", u.RequestURI(), "")
	if r.status != 303 {
		b.e.t.Fatalf("callback %d %s", r.status, r.body)
	}
	return r.header.Get("Location")
}

func (b *browser) signIn(request string) {
	b.e.t.Helper()
	r := b.send("GET", "/approve/"+request+"/sign-in", "")
	if to := b.atHCB(r.header.Get("Location")); to != "/approve/"+request+"?hcb=connected" {
		b.e.t.Fatal(to)
	}
}

// tool calls an MCP tool and returns its structured data.
func (e *env) tool(key, name, args string) (map[string]any, bool) {
	e.t.Helper()
	out := e.rpc(key, "tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
	r, ok := out["result"].(map[string]any)
	if !ok {
		e.t.Fatalf("%s: %v", name, out)
	}
	if r["isError"] == true {
		return r, false
	}
	v, _ := r["structuredContent"].(map[string]any)
	return v, true
}

func (e *env) rpc(key, method, params string) map[string]any {
	e.t.Helper()
	r := e.send("POST", "/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params), func(r *http.Request) {
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
	})
	return object(e.t, r.body)
}

// must is tool for calls that have to work.
func (e *env) must(key, name, args string) map[string]any {
	e.t.Helper()
	v, ok := e.tool(key, name, args)
	if !ok {
		e.t.Fatalf("%s: %v", name, v)
	}
	return v
}

func (e *env) refused(key, name, args, words string) {
	e.t.Helper()
	v, ok := e.tool(key, name, args)
	if ok || !strings.Contains(fmt.Sprint(v["content"]), words) {
		e.t.Errorf("%s %s: %v, want an error with %q", name, args, v, words)
	}
}

func (e *env) count(sql string) int {
	e.t.Helper()
	var n int
	if err := e.store.Pool.QueryRow(e.t.Context(), sql).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// settled waits until no run holds more than it has cost.
func (e *env) settled() {
	e.t.Helper()
	e.eventually("the runs to settle", func() bool {
		return e.count("SELECT count(*) FROM runs WHERE state <> 'finished' OR check_at IS NOT NULL") == 0
	})
}

// charge is the limit that Apify got for a run, counted in the order of starts.
func (e *env) charge(n int) string {
	e.t.Helper()
	all := e.apify.Runs()
	if n >= len(all) {
		e.t.Fatalf("there are only %d runs", len(all))
	}
	return all[n].MaxCharge
}

const approval = `{"approve":true,"hcb_org_id":"org_child1","name":"demo","max_limit_usd":%s}`

// The whole story of an agent that needs ten dollars.
func TestAgentGetsAToken(t *testing.T) {
	e := newEnv(t)
	e.connect("/connections/link", `{"purpose":"ledger"}`, "parent")
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "2.5"} }
	})
	req := e.must("", "request_token", `{"max_limit_usd":10,"reason":"Collect public example pages","expires_in_hours":24}`)
	id, claim := str(req["request_id"]), str(req["claim_token"])
	check := fmt.Sprintf(`{"request_id":%q,"claim_token":%q}`, id, claim)
	if req["status"] != "pending" || req["approval_url"] != "https://proxy.example.com/approve/"+id || !strings.HasPrefix(claim, "apxc_") {
		t.Fatalf("%v", req)
	}
	if v := e.must("", "check_token_request", check); v["status"] != "pending" || v["token"] != nil {
		t.Errorf("%v", v)
	}

	b := e.browser("owner")
	if r := b.send("GET", "/approve/"+id, ""); r.status != 200 || !strings.Contains(r.header.Get("Content-Security-Policy"), "frame-ancestors 'none'") || r.header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("%d %v", r.status, r.header)
	}
	if v := b.json(200, "GET", "/approve/"+id+"/state", ""); v["signed_in"] != false || v["reason"] != "Collect public example pages" || v["code"] != nil || v["claim_token"] != nil {
		t.Errorf("%v", v)
	}
	b.signIn(id)
	if n := len(items(b.json(200, "GET", "/approve/"+id+"/organizations", ""))); n != 2 {
		t.Errorf("%d organizations", n)
	}
	// The person allows less than the agent wants.
	if v := b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "6")); v["status"] != "approved" || v["max_limit_usd"] != "6" {
		t.Errorf("%v", v)
	}

	// Twenty copies of the agent collect at once. One gets the token.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var token string
	got := 0
	for range 20 {
		wg.Go(func() {
			v, _ := e.tool("", "check_token_request", check)
			mu.Lock()
			defer mu.Unlock()
			if s := str(v["token"]); s != "" {
				token, got = s, got+1
			}
		})
	}
	wg.Wait()
	if got != 1 || e.count("SELECT count(*) FROM api_keys") != 1 {
		t.Fatalf("%d tokens given out", got)
	}
	if v := e.must("", "check_token_request", check); v["status"] != "claimed" || v["token"] != nil || v["organization"].(map[string]any)["name"] != "Child One" {
		t.Errorf("%v", v)
	}

	// It works at the API and as an MCP token, until the limit.
	if r := e.proxy(token, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", `{"n":1}`); r.status != 201 || e.run().MaxCharge != "5" {
		t.Errorf("%d %s", r.status, r.body)
	}
	e.settled()
	run := e.must("", "call-actor", fmt.Sprintf(`{"actor":"example/scraper","input":{"n":2},"token":%q}`, token))
	if run["status"] != "SUCCEEDED" || e.charge(1) != "3.5" {
		t.Errorf("%v %s", run, e.charge(1))
	}
	e.settled()
	if v := e.must(token, "call-actor", `{"actor":"example/scraper","input":{"n":3}}`); v["status"] != "SUCCEEDED" || e.charge(2) != "1" {
		t.Errorf("%v %s", v, e.charge(2))
	}
	e.settled()
	status := e.must(token, "get_token_status", `{}`)
	if status["status"] != "exhausted" || status["spent_usd"] != "7.5" || status["billed_usd"] != "6" || status["unbilled_usd"] != "1.5" || status["remaining_usd"] != "0" || status["organization"] != "Child One" {
		t.Errorf("%v", status)
	}
	e.refused(token, "call-actor", `{"actor":"example/scraper","input":{"n":4}}`, "402")

	// The chosen organization pays, with no other sign-in. Apify charged more
	// than the last run was allowed, but the person agreed to 6 and no more.
	e.eventually("the payment", func() bool {
		var sum int64
		for _, x := range e.hcb.Transfers() {
			if x.From == "org_child1" && x.To == "org_parent" {
				sum += x.Cents
			}
		}
		return sum == 600
	})
	for _, s := range []string{token, claim, fakeapify.Token, "hcb-access", "hcb-refresh", "state="} {
		if strings.Contains(e.logs.String(), s) {
			t.Errorf("%q is in the logs", s)
		}
	}
	for _, v := range maps.All(b.cookies) {
		if strings.Contains(e.logs.String(), v) {
			t.Error("a cookie is in the logs")
		}
	}
	if n := e.count("SELECT count(*) FROM token_requests r WHERE r::text LIKE '%" + claim + "%' OR r::text LIKE '%" + token + "%'"); n != 0 {
		t.Error("a secret is in the database")
	}
}

// An agent knows the request and its claim secret. That must never be enough.
func TestAgentCannotApprove(t *testing.T) {
	e := newEnv(t)
	req := e.must("", "request_token", `{"max_limit_usd":10}`)
	id, claim := str(req["request_id"]), str(req["claim_token"])
	approve := fmt.Sprintf(`{"request_id":%q,"approve":true,"hcb_org_id":"org_child1","max_limit_usd":10`, id)
	try := func(when string) {
		t.Helper()
		e.refused("", "app_decide_request", approve+`}`, "code is wrong")
		for _, code := range []string{"", "AAAA-AAAA", claim, id} {
			e.refused("", "app_decide_request", approve+fmt.Sprintf(`,"code":%q}`, code), "code is wrong")
			e.refused("", "app_list_organizations", fmt.Sprintf(`{"request_id":%q,"code":%q}`, id, code), "code is wrong")
		}
		other := e.browser("owner")
		if r := other.send("POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "10")); r.status != 403 {
			t.Errorf("%s: approved without a session: %d %s", when, r.status, r.body)
		}
		if r := other.send("GET", "/approve/"+id+"/organizations", ""); r.status != 403 || strings.Contains(r.body, "Child") {
			t.Errorf("%s: %d %s", when, r.status, r.body)
		}
		if v := e.must("", "app_get_request", fmt.Sprintf(`{"request_id":%q}`, id)); v["status"] != "pending" || v["code"] != nil || v["organizations"] != nil || v["claim_token"] != nil {
			t.Errorf("%s: %v", when, v)
		}
		if v := e.must("", "check_token_request", fmt.Sprintf(`{"request_id":%q,"claim_token":%q}`, id, claim)); v["token"] != nil || v["code"] != nil {
			t.Errorf("%s: %v", when, v)
		}
	}
	try("before")
	// Nor while the person is signed in. The guesses above do not count
	// against a code that did not exist.
	b := e.browser("owner")
	b.signIn(id)
	code := str(b.json(200, "GET", "/approve/"+id+"/state", "")["code"])
	if len(code) != 9 {
		t.Fatalf("%q", code)
	}
	try("signed in")
	if e.count("SELECT count(*) FROM api_keys") != 0 {
		t.Error("a token was made")
	}
	// Now the code is dead, but the browser still works.
	e.refused("", "app_decide_request", approve+fmt.Sprintf(`,"code":%q}`, code), "code is wrong")
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "10"))
	for name, args := range map[string]string{"no claim": fmt.Sprintf(`{"request_id":%q}`, id), "wrong claim": fmt.Sprintf(`{"request_id":%q,"claim_token":"apxc_wrong"}`, id),
		"the ID": fmt.Sprintf(`{"request_id":%q,"claim_token":%q}`, id, id), "no such request": `{"request_id":"00000000-0000-0000-0000-000000000000","claim_token":"x"}`, "not an ID": `{"request_id":"'","claim_token":"x"}`} {
		if v, ok := e.tool("", "check_token_request", args); ok {
			t.Errorf("%s: %v", name, v)
		}
	}
}

func TestApproveInTheApp(t *testing.T) {
	e := newEnv(t)
	req := e.must("", "request_token", `{"max_limit_usd":"10"}`)
	id := str(req["request_id"])
	b := e.browser("owner")
	b.signIn(id)
	code := str(b.json(200, "GET", "/approve/"+id+"/state", "")["code"])
	orgs := items(map[string]any{"items": e.must("", "app_list_organizations", fmt.Sprintf(`{"request_id":%q,"code":%q}`, id, code))["organizations"]})
	if len(orgs) != 2 || orgs[0]["name"] != "Child One" || orgs[0]["balance_cents"] != 50000.0 {
		t.Fatalf("%v", orgs)
	}
	v := e.must("", "app_decide_request", fmt.Sprintf(`{"request_id":%q,"code":%q,"approve":true,"hcb_org_id":"org_child2","max_limit_usd":4,"per_run_limit_usd":2,"name":"small"}`, id, code))
	if v["status"] != "approved" || v["max_limit_usd"] != "4" || v["per_run_limit_usd"] != "2" {
		t.Errorf("%v", v)
	}
	// The approval used the sign-in up.
	e.refused("", "app_list_organizations", fmt.Sprintf(`{"request_id":%q,"code":%q}`, id, code), "code is wrong")
	if r := b.send("GET", "/approve/"+id+"/organizations", ""); r.status != 403 {
		t.Errorf("%d", r.status)
	}
}

func TestSignInOfAnotherBrowserIsNotAccepted(t *testing.T) {
	e := newEnv(t)
	id := str(e.must("", "request_token", `{"max_limit_usd":10}`)["request_id"])
	victim, attacker := e.browser("owner"), e.browser("nobody")
	// The attacker starts and sends the HCB link to the victim.
	link := attacker.send("GET", "/approve/"+id+"/sign-in", "").header.Get("Location")
	if to := victim.atHCB(link); to != "/approve/"+id+"?hcb=expired" {
		t.Error(to)
	}
	for name, b := range map[string]*browser{"victim": victim, "attacker": attacker} {
		if v := b.json(200, "GET", "/approve/"+id+"/state", ""); v["signed_in"] != false {
			t.Errorf("%s is signed in", name)
		}
	}
	// A session for one request is worth nothing for another.
	other := str(e.must("", "request_token", `{"max_limit_usd":10}`)["request_id"])
	victim.signIn(other)
	victim.cookies["__Host-hcb-"+id] = victim.cookies["__Host-hcb-"+other]
	if r := victim.send("POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "10")); r.status != 403 {
		t.Errorf("%d %s", r.status, r.body)
	}
	victim.cookies["__Host-hcb-admin"], victim.admin = victim.cookies["__Host-hcb-"+other], true
	if v := victim.json(200, "GET", "/admin/api/hcb", ""); v["signed_in"] != false {
		t.Error("a request's session opens the admin site")
	}
}

// signedIn makes a request and signs a manager in to decide it.
func (e *env) signedIn() (string, *browser) {
	e.t.Helper()
	id := str(e.must("", "request_token", `{"max_limit_usd":10}`)["request_id"])
	b := e.browser("owner")
	b.signIn(id)
	return id, b
}

func TestDecisions(t *testing.T) {
	e := newEnv(t)
	e.hcb.AddOrg(fakehcb.Org{ID: "org_read", Slug: "read", Name: "Reader Example"}, "owner", fakehcb.Reader)
	id, b := e.signedIn()
	for name, c := range map[string]struct {
		body   string
		status int
	}{
		"only a reader": {`{"approve":true,"hcb_org_id":"org_read","max_limit_usd":5}`, 403}, "not a member": {`{"approve":true,"hcb_org_id":"org_parent","max_limit_usd":5}`, 403},
		"no organization": {`{"approve":true,"max_limit_usd":5}`, 403}, "over the month": {fmt.Sprintf(approval, "50.01"), 400}, "zero": {fmt.Sprintf(approval, "0"), 400},
		"negative": {fmt.Sprintf(approval, "-5"), 400}, "no limit": {`{"approve":true,"hcb_org_id":"org_child1"}`, 400}, "text": {fmt.Sprintf(approval, `"ten"`), 400},
		"run over limit": {`{"approve":true,"hcb_org_id":"org_child1","max_limit_usd":3,"per_run_limit_usd":4}`, 400}, "run over default": {`{"approve":true,"hcb_org_id":"org_child1","max_limit_usd":10,"per_run_limit_usd":6}`, 400},
		"typo": {`{"approve":true,"hcb_org_id":"org_child1","max_limit":3}`, 400}, "not JSON": {`{`, 400},
	} {
		if r := b.send("POST", "/approve/"+id+"/decide", c.body); r.status != c.status || !strings.Contains(r.body, `"error"`) {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if e.count("SELECT count(*) FROM accounts") != 0 || e.count("SELECT count(*) FROM hcb_connection_orgs") != 0 {
		t.Error("a refused approval left something behind")
	}
	// A page on another site cannot approve with the person's cookie.
	r := e.send("POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"), func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		r.AddCookie(&http.Cookie{Name: "__Host-hcb-" + id, Value: b.cookies["__Host-hcb-"+id]})
	})
	if r.status != 403 {
		t.Errorf("%d", r.status)
	}
	// Two clicks make one decision.
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for range 5 {
		wg.Go(func() {
			r := e.send("POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"), func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: "__Host-hcb-" + id, Value: b.cookies["__Host-hcb-"+id]})
			})
			mu.Lock()
			codes[r.status]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if codes[200] != 1 || codes[500] != 0 {
		t.Errorf("%v", codes)
	}

	deniedID, denied := e.signedIn()
	denied.json(200, "POST", "/approve/"+deniedID+"/decide", `{"approve":false}`)
	if r := denied.send("POST", "/approve/"+deniedID+"/decide", fmt.Sprintf(approval, "5")); r.status != 409 {
		t.Errorf("approved after the denial: %d %s", r.status, r.body)
	}
	lateID, late := e.signedIn()
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE token_requests SET expires_at = now() WHERE id = $1", lateID); err != nil {
		t.Fatal(err)
	}
	if r := late.send("POST", "/approve/"+lateID+"/decide", fmt.Sprintf(approval, "5")); r.status != 409 {
		t.Errorf("approved after the end: %d %s", r.status, r.body)
	}
	if v := late.json(200, "GET", "/approve/"+lateID+"/state", ""); v["status"] != "expired" {
		t.Errorf("%v", v)
	}
	// The role is checked at the decision, not when the list was shown.
	demotedID, demoted := e.signedIn()
	e.hcb.SetRole("owner", "org_child1", fakehcb.Member)
	if r := demoted.send("POST", "/approve/"+demotedID+"/decide", fmt.Sprintf(approval, "5")); r.status != 403 {
		t.Errorf("%d %s", r.status, r.body)
	}
}

func TestUncollectedTokenExpires(t *testing.T) {
	e := newEnv(t)
	req := e.must("", "request_token", `{"max_limit_usd":10}`)
	id := str(req["request_id"])
	b := e.browser("owner")
	b.signIn(id)
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"))
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE token_requests SET expires_at = now() WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	v := e.must("", "check_token_request", fmt.Sprintf(`{"request_id":%q,"claim_token":%q}`, id, str(req["claim_token"])))
	if v["status"] != "expired" || v["token"] != nil || e.count("SELECT count(*) FROM api_keys") != 0 {
		t.Errorf("%v", v)
	}
}

func TestPersonMakesATokenOnThePage(t *testing.T) {
	e := newEnv(t)
	b := e.browser("owner")
	v := b.json(200, "POST", "/approve/", `{"max_limit_usd":5,"name":"mine"}`)
	id := str(v["request_id"])
	b.signIn(id)
	b.json(200, "POST", "/approve/"+id+"/decide", fmt.Sprintf(approval, "5"))
	got := b.json(200, "POST", "/approve/"+id+"/claim", fmt.Sprintf(`{"claim_token":%q}`, str(v["claim_token"])))
	if r := e.proxy(str(got["token"]), "GET", "/v2/users/me", ""); r.status != 200 || got["mcp_url"] != "https://proxy.example.com/mcp" {
		t.Errorf("%d %v", r.status, got)
	}
}

func TestDeniedAtHCB(t *testing.T) {
	e := newEnv(t)
	id := str(e.must("", "request_token", `{"max_limit_usd":10}`)["request_id"])
	b := e.browser("owner")
	u, err := url.Parse(b.send("GET", "/approve/"+id+"/sign-in", "").header.Get("Location"))
	if err != nil || u == nil {
		t.Fatal(err)
	}
	r := b.send("GET", "/oauth/hcb/callback?error=access_denied&state="+u.Query().Get("state"), "")
	if r.status != 303 || r.header.Get("Location") != "/approve/"+id+"?hcb=denied" {
		t.Errorf("%d %v", r.status, r.header)
	}
	// An agent that asks for a missing request gets no redirect to HCB.
	if r := b.send("GET", "/approve/00000000-0000-0000-0000-000000000000/sign-in", ""); r.status != 303 || !strings.HasPrefix(r.header.Get("Location"), "/approve/") || len(r.header.Values("Set-Cookie")) != 0 {
		t.Errorf("%d %v", r.status, r.header)
	}
}

func TestRequestLimits(t *testing.T) {
	e := newEnv(t)
	from := func(address string) bool {
		r := e.send("POST", "/approve/", `{"max_limit_usd":1}`, func(r *http.Request) { r.Header.Set("X-Forwarded-For", "198.51.100.1, "+address) })
		if r.status != 200 && r.status != 429 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		return r.status == 200
	}
	made := 0
	for range 15 {
		if from("203.0.113.5") {
			made++
		}
	}
	if made != 10 || !from("203.0.113.6") {
		t.Errorf("%d requests from one address", made)
	}
	if _, err := e.store.Pool.Exec(t.Context(), "INSERT INTO token_requests (claim_hash, name, max_spend_micros, expires_at) SELECT sha256(n::text::bytea), 'x', 1, now() + interval '1 hour' FROM generate_series(1, 1000) n"); err != nil {
		t.Fatal(err)
	}
	if from("203.0.113.7") {
		t.Error("the number of open requests is not bounded")
	}
}

func TestRequestsCanBeTurnedOff(t *testing.T) {
	e := newEnv(t, "TOKEN_REQUESTS_ENABLED", "false")
	e.refused("", "request_token", `{"max_limit_usd":10}`, "turned off")
	e = newEnvMore(t, "BILLING_ENABLED", "false", "HCB_CLIENT_ID", "")
	e.refused("", "request_token", `{"max_limit_usd":10}`, "HCB_CLIENT_ID")
}

func TestStrangeText(t *testing.T) {
	e := newEnv(t)
	v := e.must("", "request_token", `{"max_limit_usd":10,"name":"a\u202eb\u0000\nc","reason":"`+strings.Repeat("x", 2000)+`"}`)
	if v["name"] != "ab c" || len([]rune(str(v["reason"]))) != 500 {
		t.Errorf("%q %d", v["name"], len(str(v["reason"])))
	}
	for _, bad := range []string{`{}`, `{"max_limit_usd":0}`, `{"max_limit_usd":-1}`, `{"max_limit_usd":10001}`, `{"max_limit_usd":"1e9"}`, `{"max_limit_usd":10,"per_run_limit_usd":11}`,
		`{"max_limit_usd":10,"expires_in_hours":0}`, `{"max_limit_usd":10,"expires_in_hours":1.5}`, `{"max_limit_usd":10,"expires_in_hours":100000}`, `{"max_limit_usd":10,"limit":5}`, `{"max_limit_usd":[1]}`, `[]`} {
		if v, ok := e.tool("", "request_token", bad); ok {
			t.Errorf("%s: %v", bad, v)
		}
	}
}
