package app

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// behind are the settings of a server whose reverse proxy is the test itself.
var behind = []string{"CLIENT_IP_HEADER", "X-Forwarded-For", "TRUSTED_PROXIES", "127.0.0.1, ::1"}

func sentBy(address string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("X-Forwarded-For", address) }
}

// ask makes a token request from an address, and returns its ID or "".
func (e *env) ask(address string) string {
	e.t.Helper()
	r := e.send("POST", "/approve/", `{"max_limit_usd":1}`, sentBy(address))
	if r.status != 200 && r.status != 429 {
		e.t.Fatalf("%d %s", r.status, r.body)
	}
	return str(object(e.t, r.body)["request_id"])
}

func TestOpenRequestsPerNetwork(t *testing.T) {
	e := newEnv(t, append(behind, "MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK", "3")...)
	full := func(name, address string) {
		t.Helper()
		if e.ask(address) != "" {
			t.Errorf("%s: a network has more than its share", name)
		}
	}
	var ids [3]string
	for i := range ids {
		if ids[i] = e.ask("203.0.113.5"); ids[i] == "" {
			t.Fatal("refused below the limit")
		}
	}
	full("IPv4", "203.0.113.5")
	full("the same address as IPv6", "::ffff:203.0.113.5")
	if e.ask("203.0.113.6") == "" {
		t.Error("one network took the places of another")
	}
	// One customer can have a whole /48 of IPv6, which is many /64.
	for _, a := range []string{"2001:db8:1::1", "2001:db8:1:1::1", "2001:db8:1:ffff::1"} {
		if e.ask(a) == "" {
			t.Errorf("%s refused", a)
		}
	}
	full("IPv6", "2001:db8:1:8000::1")
	if e.ask("2001:db8:2::1") == "" {
		t.Error("the next IPv6 network is refused")
	}
	// Agents ask through MCP, with the same limit and a clear answer.
	r := e.send("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_token","arguments":{"max_limit_usd":1}}}`, sentBy("203.0.113.5"))
	if !strings.Contains(r.body, "your network has too many open token requests") {
		t.Errorf("%s", r.body)
	}

	// Whatever is not open anymore makes room.
	if r := e.send("POST", "/approve/"+ids[0]+"/decide", `{"approve":false}`, nil); r.status != 200 {
		t.Fatal(r.body)
	}
	if e.ask("203.0.113.5") == "" {
		t.Error("a denied request counts")
	}
	full("after the denial", "203.0.113.5")
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE token_requests SET expires_at = now() WHERE id = $1", ids[1]); err != nil {
		t.Fatal(err)
	}
	if e.ask("203.0.113.5") == "" {
		t.Error("an expired request counts")
	}
	b := e.browser("owner")
	b.signIn(ids[2])
	b.json(200, "POST", "/approve/"+ids[2]+"/decide", fmt.Sprintf(approval, "1"))
	if e.ask("203.0.113.5") == "" {
		t.Error("an approved request counts")
	}
	full("at the end", "203.0.113.5")
}

// Replicas share the limit, and nobody gets past it by being quick.
func TestOpenRequestsPerNetworkAtOnce(t *testing.T) {
	e := newEnv(t, append(behind, "MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK", "3")...)
	other := *e
	other.start()
	t.Cleanup(other.stop)
	var wg sync.WaitGroup
	for _, replica := range []*env{e, &other} {
		for range 8 {
			wg.Go(func() { replica.ask("203.0.113.5") })
		}
	}
	wg.Wait()
	if n := e.count("SELECT count(*) FROM token_requests"); n != 3 {
		t.Errorf("%d open requests", n)
	}
}

func TestOpenRequestsPerNetworkTurnedOff(t *testing.T) {
	e := newEnv(t, append(behind, "MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK", "0")...)
	if _, err := e.store.Pool.Exec(t.Context(), "INSERT INTO token_requests (claim_hash, name, max_spend_micros, expires_at, network) SELECT sha256(n::text::bytea), 'x', 1, now() + interval '1 hour', '203.0.113.5' FROM generate_series(1, 999) n"); err != nil {
		t.Fatal(err)
	}
	if e.ask("203.0.113.5") == "" {
		t.Error("refused without a limit")
	}
	if e.ask("203.0.113.6") != "" {
		t.Error("the limit of all networks together is gone")
	}
}

// What an address asked is no record to keep.
func TestNetworksAreForgotten(t *testing.T) {
	e := newEnv(t, behind...)
	open, denied, late := e.ask("203.0.113.5"), e.ask("203.0.113.5"), e.ask("203.0.113.5")
	e.send("POST", "/approve/"+denied+"/decide", `{"approve":false}`, nil)
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE token_requests SET expires_at = now() WHERE id = $1", late); err != nil {
		t.Fatal(err)
	}
	a, err := New(e.cfg, e.store, e.logger())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.cleanUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := e.count("SELECT count(*) FROM token_requests WHERE network IS NOT NULL"); n != 1 || e.count("SELECT count(*) FROM token_requests WHERE network = '203.0.113.5' AND id = '"+open+"'") != 1 {
		t.Errorf("%d networks are stored", n)
	}
}

// Anybody can write a header, so it counts only when the proxy sent it.
func TestClientAddressHeader(t *testing.T) {
	for name, c := range map[string]struct {
		vars []string
		// trusted says whether X-Forwarded-For decides.
		trusted bool
	}{
		"not set":          {nil, false},
		"another peer":     {[]string{"CLIENT_IP_HEADER", "X-Forwarded-For", "TRUSTED_PROXIES", "192.0.2.0/24"}, false},
		"another header":   {[]string{"CLIENT_IP_HEADER", "X-Client-Example", "TRUSTED_PROXIES", "127.0.0.1,::1"}, false},
		"from the proxy":   {behind, true},
		"in another case":  {[]string{"CLIENT_IP_HEADER", "x-forwarded-for", "TRUSTED_PROXIES", "127.0.0.0/8,::1"}, true},
		"proxies as IPv6s": {[]string{"CLIENT_IP_HEADER", "X-Forwarded-For", "TRUSTED_PROXIES", "::ffff:127.0.0.0/104,::1"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, append(c.vars, "MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK", "1")...)
			if e.ask("203.0.113.5") == "" {
				t.Fatal("the first request is refused")
			}
			if got := e.ask("203.0.113.6") != ""; got != c.trusted {
				t.Errorf("the header decided: %t, want %t", got, c.trusted)
			}
		})
	}
}

// The client address is nothing that Apify should get.
func TestClientAddressStaysHere(t *testing.T) {
	e := newEnv(t, "CLIENT_IP_HEADER", "X-Client-Example", "TRUSTED_PROXIES", "127.0.0.1,::1")
	_, key := e.account("Alpha", "child-one")
	var mu sync.Mutex
	seen, leaked := 0, false
	e.apify.Change(func() {
		e.apify.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
			mu.Lock()
			defer mu.Unlock()
			if r.Header.Get("X-Marker-Example") != "" {
				seen, leaked = seen+1, leaked || r.Header.Get("X-Client-Example") != ""
			}
			return false
		}
	})
	for _, c := range [][2]string{{"GET", "/v2/acts/actPublic1"}, {"POST", "/v2/acts/actPublic1/runs"}} {
		e.send(c[0], c[1], "", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+key)
			r.Header.Set("X-Client-Example", "203.0.113.5")
			r.Header.Set("X-Marker-Example", "1")
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if seen < 2 || leaked {
		t.Errorf("%d requests, leaked %t", seen, leaked)
	}
}

func signInFrom(address, pass string) func(*http.Request) {
	return func(r *http.Request) { r.SetBasicAuth("operator", pass); r.Header.Set("X-Forwarded-For", address) }
}

// The times and the other cases are in the tests of the admin package.
func TestWrongAdminPasswordsSlowOneNetworkDown(t *testing.T) {
	e := newEnv(t, behind...)
	wrong := 0
	var r reply
	for range 100 {
		if r = e.send("GET", "/admin/api/overview", "", signInFrom(fmt.Sprintf("2001:db8:1:%x::1", wrong), "wrong-example")); r.status != 401 {
			break
		}
		wrong++
	}
	if r.status != 429 || wrong < 5 || r.header.Get("Retry-After") == "" || !strings.Contains(r.body, "Too many wrong passwords") {
		t.Fatalf("%d after %d wrong passwords: %s", r.status, wrong, r.body)
	}
	if r := e.send("GET", "/admin/api/overview", "", signInFrom("2001:db8:2::1", password)); r.status != 200 {
		t.Errorf("a stranger locked the operator out: %d", r.status)
	}
	if r := e.send("GET", "/approve/", "", sentBy("2001:db8:1::1")); r.status != 200 {
		t.Errorf("another page is refused: %d", r.status)
	}
}

// Without the settings, all clients of a reverse proxy are one network.
func TestMissingProxySettingsAreLogged(t *testing.T) {
	const words = "count as one network"
	e := newEnv(t)
	e.send("POST", "/approve/", `{"max_limit_usd":1}`, nil)
	if strings.Contains(e.logs.String(), words) {
		t.Error("logged without a reverse proxy")
	}
	e.ask("203.0.113.5")
	e.ask("203.0.113.6")
	if n := strings.Count(e.logs.String(), words); n != 1 || strings.Contains(e.logs.String(), "203.0.113.") {
		t.Errorf("logged %d times\n%s", n, e.logs)
	}
	e = newEnvMore(t, behind...)
	e.ask("203.0.113.5")
	if strings.Contains(e.logs.String(), words) {
		t.Error("logged with good settings")
	}
	e.send("POST", "/approve/", `{"max_limit_usd":1}`, nil)
	if !strings.Contains(e.logs.String(), words) {
		t.Error("a proxy that does not send the header is not logged")
	}
}
