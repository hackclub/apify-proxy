package app

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// connections is everything that the end of a link could change.
func (e *env) connections() string {
	e.t.Helper()
	var s string
	err := e.store.Pool.QueryRow(e.t.Context(), `SELECT concat_ws(E'\n',
		(SELECT string_agg(c::text, E'\n' ORDER BY id) FROM hcb_connections c),
		(SELECT string_agg(o::text, E'\n' ORDER BY connection_id, org_id) FROM hcb_connection_orgs o),
		(SELECT string_agg(s::text, E'\n' ORDER BY state_hash) FROM oauth_states s))`).Scan(&s)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// startLink asks for a link as the operator and returns its page at HCB.
func (b *browser) startLink(purpose string) string {
	b.e.t.Helper()
	return str(b.json(200, "POST", "/admin/api/connections/link", fmt.Sprintf(`{"purpose":%q}`, purpose))["url"])
}

// approve approves a link at HCB and returns the way back, which is not
// followed yet.
func (e *env) approve(page, user string) string {
	e.t.Helper()
	u, err := url.Parse(e.hcb.Authorize(page, user))
	if err != nil || u == nil || u.Path != "/oauth/hcb/callback" {
		e.t.Fatalf("%v %v", u, err)
	}
	return u.RequestURI()
}

// linkCookies returns the names of the cookies of open links.
func (b *browser) linkCookies() []string {
	var out []string
	for k := range b.cookies {
		if strings.HasPrefix(k, "__Host-hcb-link-") {
			out = append(out, k)
		}
	}
	return out
}

var linkUsers = map[string]string{"service": "service", "ledger": "parent"}

func TestLinkBelongsToTheBrowserThatStartedIt(t *testing.T) {
	for purpose, user := range linkUsers {
		t.Run(purpose, func(t *testing.T) {
			e := newEnv(t, "BILLING_INTERVAL", "1h")
			a := e.operator(user)
			if r := a.send("GET", e.approve(a.startLink(purpose), user), ""); r.status != 200 {
				t.Fatalf("%d %s", r.status, r.body)
			}
			back := e.approve(a.startLink(purpose), user)
			stranger, operator, unfinished := e.browser("owner"), e.operator("owner"), e.operator("owner")
			operator.send("GET", "/admin/", "")
			unfinished.startLink(purpose)
			before := e.connections()
			for name, b := range map[string]*browser{"no cookie": stranger, "another operator": operator, "another link": unfinished} {
				r := b.send("GET", back, "")
				if r.status != 403 || !strings.Contains(r.body, "browser") || len(r.header.Values("Set-Cookie")) != 0 {
					t.Errorf("%s: %d %s %v", name, r.status, r.body, r.header)
				}
				if e.connections() != before {
					t.Fatalf("%s: the callback changed something", name)
				}
			}
			// It was not used up, and HCB did not see the code.
			if r := a.send("GET", back, ""); r.status != 200 || !strings.Contains(r.body, "Connected to") {
				t.Fatalf("the browser that started: %d %s", r.status, r.body)
			}
			if n := e.count("SELECT count(*) FROM hcb_connections WHERE status = 'active'"); n != 1 || len(a.linkCookies()) != 0 {
				t.Errorf("%d connections, cookies %v", n, a.linkCookies())
			}
			before = e.connections()
			for name, b := range map[string]*browser{"same browser": a, "stranger": stranger} {
				if r := b.send("GET", back, ""); r.status != 400 || e.connections() != before {
					t.Errorf("used twice by %s: %d %s", name, r.status, r.body)
				}
			}
		})
	}
}

// A link for one organization is sent to a person there.
func TestTransferLinkWorksInAnotherBrowser(t *testing.T) {
	e := newEnv(t)
	id, _ := e.account("Alpha", "child-one")
	a, b := e.operator("service"), e.browser("owner")
	page := str(a.json(200, "POST", "/admin/api/accounts/"+id+"/link", "{}")["url"])
	if len(a.linkCookies()) != 0 {
		t.Errorf("cookies %v", a.linkCookies())
	}
	back := e.approve(page, "owner")
	if r := b.send("GET", back, ""); r.status != 200 || len(r.header.Values("Set-Cookie")) != 0 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if r := b.send("GET", back, ""); r.status != 400 {
		t.Errorf("used twice: %d %s", r.status, r.body)
	}
	if v := e.admin(200, "GET", "/accounts/"+id, ""); v["linked"] != true {
		t.Errorf("%v", v)
	}
}

func TestOpenLinksOfOneBrowser(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	a := e.operator("service")
	first, second, ledger := e.approve(a.startLink("service"), "service"), e.approve(a.startLink("service"), "service"), e.approve(a.startLink("ledger"), "parent")
	if len(a.linkCookies()) != 3 {
		t.Fatalf("cookies %v", a.linkCookies())
	}
	// Tabs do not disturb each other, in any order.
	for i, back := range []string{second, ledger, first} {
		if r := a.send("GET", back, ""); r.status != 200 {
			t.Errorf("%d: %d %s", i, r.status, r.body)
		}
	}
	if len(a.linkCookies()) != 0 {
		t.Errorf("cookies %v", a.linkCookies())
	}
}

func TestBadLinkCookies(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	a := e.operator("service")
	a.signInAdmin()
	back := e.approve(a.startLink("service"), "service")
	mine := a.linkCookies()
	a.startLink("ledger")
	if len(mine) != 1 || len(a.linkCookies()) != 2 {
		t.Fatalf("cookies %v", a.linkCookies())
	}
	name, good := mine[0], a.cookies[mine[0]]
	before := e.connections()
	values := map[string]string{"empty": "", "cut off": good[:len(good)-1], "longer": good + "x", "junk": "%00\u00e9", "signed in": a.cookies["__Host-hcb-admin"]}
	for _, other := range a.linkCookies() {
		if other != name {
			values["another purpose"] = a.cookies[other]
		}
	}
	for what, v := range values {
		b := e.operator("owner")
		b.cookies[name] = v
		if r := b.send("GET", back, ""); r.status != 403 || e.connections() != before {
			t.Errorf("%s: %d %s", what, r.status, r.body)
		}
	}
	// The secret counts only for its own link, under its own name.
	b := e.operator("owner")
	b.cookies["__Host-hcb-link-other"] = good
	if r := b.send("GET", back, ""); r.status != 403 || e.connections() != before {
		t.Errorf("another name: %d %s", r.status, r.body)
	}
	// A refusal at HCB ends nothing, whoever reports it.
	u, err := url.Parse(back)
	if err != nil || u == nil {
		t.Fatal(err)
	}
	denied := "/oauth/hcb/callback?error=access_denied&state=" + u.Query().Get("state")
	for _, b := range []*browser{a, b} {
		if r := b.send("GET", denied, ""); r.status != 400 || e.connections() != before {
			t.Errorf("denied: %d %s", r.status, r.body)
		}
	}
	if r := a.send("GET", back, ""); r.status != 200 {
		t.Errorf("%d %s", r.status, r.body)
	}
}

func TestStaleLinks(t *testing.T) {
	for name, c := range map[string]struct {
		sql    string
		status int
	}{
		"expired": {"UPDATE oauth_states SET expires_at = now() - interval '1 second'", 400},
		// Nobody knows which browser started it.
		"from before the upgrade": {"UPDATE oauth_states SET browser_hash = NULL", 403},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "BILLING_INTERVAL", "1h")
			a := e.operator("service")
			if r := a.send("GET", e.approve(a.startLink("service"), "service"), ""); r.status != 200 {
				t.Fatalf("%d %s", r.status, r.body)
			}
			back := e.approve(a.startLink("service"), "service")
			if _, err := e.store.Pool.Exec(t.Context(), c.sql); err != nil {
				t.Fatal(err)
			}
			if r := a.send("GET", back, ""); r.status != c.status {
				t.Errorf("%d %s, want %d", r.status, r.body, c.status)
			}
			if n := e.count("SELECT count(*) FROM hcb_connections"); n != 1 || e.count("SELECT count(*) FROM hcb_connections WHERE status = 'active'") != 1 {
				t.Errorf("%d connections", n)
			}
		})
	}
}

func TestLinkEndsOnceInParallel(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	a := e.operator("service")
	back := e.approve(a.startLink("service"), "service")
	var mu sync.Mutex
	got := map[int]int{}
	var wg sync.WaitGroup
	for range 8 {
		b := e.operator("service")
		for k, v := range a.cookies {
			b.cookies[k] = v
		}
		wg.Go(func() {
			r := b.send("GET", back, "")
			mu.Lock()
			defer mu.Unlock()
			got[r.status]++
		})
	}
	wg.Wait()
	if got[200] != 1 || got[400] != 7 || e.count("SELECT count(*) FROM hcb_connections") != 1 {
		t.Errorf("%v", got)
	}
}

func TestLinkCookie(t *testing.T) {
	for public, want := range map[string]http.Cookie{
		"https://proxy.example.com": {Name: "__Host-hcb-link-", Secure: true},
		"http://localhost:8080":     {Name: "hcb-link-"},
	} {
		e := newEnvMore(t, "PUBLIC_URL", public)
		r := e.send("POST", "/admin/api/connections/link", `{"purpose":"service"}`, func(r *http.Request) { r.SetBasicAuth("operator", password) })
		found := false
		for _, c := range (&http.Response{Header: r.header}).Cookies() {
			if !strings.Contains(c.Name, "hcb-link-") {
				continue
			}
			found = true
			if !strings.HasPrefix(c.Name, want.Name) || c.Secure != want.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge < 1800 {
				t.Errorf("%s: %+v", public, c)
			}
			// Nothing but the cookie has the secret.
			if c.Value == "" || strings.Contains(r.body, c.Value) || strings.Contains(e.connections(), c.Value) || strings.Contains(e.logs.String(), c.Value) {
				t.Errorf("%s: the secret is elsewhere", public)
			}
		}
		if !found {
			t.Errorf("%s: no cookie", public)
		}
	}
}

// The right browser can fail too. That uses the link up, but replaces nothing.
func TestFailedLinkKeepsTheConnection(t *testing.T) {
	e := newEnv(t, "BILLING_INTERVAL", "1h")
	a := e.operator("parent")
	if r := a.send("GET", e.approve(a.startLink("ledger"), "parent"), ""); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	before := e.connections()
	back := e.approve(a.startLink("ledger"), "owner")
	for range 2 {
		if r := a.send("GET", back, ""); r.status != 400 || e.connections() != before || len(a.linkCookies()) != 0 {
			t.Errorf("%d %s, cookies %v", r.status, r.body, a.linkCookies())
		}
	}
}
