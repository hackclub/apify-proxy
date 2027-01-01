package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/config"
	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/fakehcb"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
	"github.com/hackclub/apify-proxy/internal/testlog"
)

const password = "admin-password-example"

type env struct {
	t     *testing.T
	store *store.Store
	apify *fakeapify.Server
	hcb   *fakehcb.Server
	mcp   *fakeapify.MCP
	cfg   *config.Config
	srv   *httptest.Server
	logs  *testlog.Buffer
	stop  func()
}

func newEnv(t *testing.T, vars ...string) *env {
	t.Helper()
	t.Parallel()
	return newEnvMore(t, vars...)
}

// newEnvMore starts another service in the same test.
func newEnvMore(t *testing.T, vars ...string) *env {
	t.Helper()
	e := &env{t: t, store: testdb.New(t), apify: fakeapify.New(t), hcb: fakehcb.New(t), mcp: fakeapify.NewMCP(t), logs: &testlog.Buffer{}}
	settings := map[string]string{
		"DATABASE_URL": "postgres://unused.example.com/x", "PUBLIC_URL": "https://proxy.example.com", "APIFY_TOKEN": fakeapify.Token,
		"APIFY_BASE_URL": e.apify.URL, "APIFY_MCP_URL": e.mcp.URL, "HCB_BASE_URL": e.hcb.URL, "HCB_CLIENT_ID": fakehcb.ClientID, "HCB_CLIENT_SECRET": fakehcb.ClientSecret,
		"HCB_PARENT_ORG_ID": "parent-example", "TOKEN_ENCRYPTION_KEY": strings.Repeat("07", 32), "ADMIN_USERNAME": "operator", "ADMIN_PASSWORD": password,
		"WORKER_INTERVAL": "20ms", "RUN_RECONCILE_INTERVAL": "30ms", "SETTLE_DELAYS": "10ms,20ms,40ms", "BILLING_INTERVAL": "20ms",
	}
	for i := 0; i+1 < len(vars); i += 2 {
		settings[vars[i]] = vars[i+1]
	}
	cfg, err := config.Load(func(k string) string { return settings[k] })
	if err != nil || cfg == nil {
		t.Fatal(err)
	}
	e.cfg = cfg
	e.start()
	t.Cleanup(func() { e.stop() })
	return e
}

func (e *env) logger() *slog.Logger {
	return logx.New(e.logs, slog.LevelDebug, e.cfg.Secrets()...)
}

// start runs the service as cmd/server does.
func (e *env) start() {
	e.t.Helper()
	a, err := New(e.cfg, e.store, e.logger())
	if err != nil || a == nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Work(ctx); close(done) }()
	e.srv = httptest.NewServer(a.Handler())
	srv := e.srv
	e.stop = sync.OnceFunc(func() { srv.Close(); cancel(); <-done })
}

type reply struct {
	status int
	header http.Header
	body   string
}

func (e *env) send(method, path, body string, edit func(*http.Request)) reply {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if edit != nil {
		edit(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp == nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, string(b)}
}

// admin calls the admin API and decodes the answer.
func (e *env) admin(status int, method, path, body string) map[string]any {
	e.t.Helper()
	r := e.send(method, "/admin/api"+path, body, func(r *http.Request) { r.SetBasicAuth("operator", password) })
	if r.status != status {
		e.t.Fatalf("%s %s = %d %s, want %d", method, path, r.status, r.body, status)
	}
	out := map[string]any{}
	if r.body != "" {
		if err := json.Unmarshal([]byte(r.body), &out); err != nil {
			e.t.Fatalf("%s: %v", r.body, err)
		}
	}
	return out
}

func (e *env) proxy(key, method, path, body string) reply {
	e.t.Helper()
	return e.send(method, path, body, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) })
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	e.t.Fatalf("timed out waiting for %s\n%s", what, e.logs)
}

// run returns the first run that reached upstream.
func (e *env) run() fakeapify.Run {
	e.t.Helper()
	all := e.apify.Runs()
	if len(all) == 0 {
		e.t.Fatal("no run reached upstream")
	}
	return all[0]
}

func str(v any) string { s, _ := v.(string); return s }

func items(v map[string]any) []map[string]any {
	out := []map[string]any{}
	list, _ := v["items"].([]any)
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// account creates an account with a key, through the admin API.
func (e *env) account(name, org string) (id, key string) {
	e.t.Helper()
	a := e.admin(201, "POST", "/accounts", fmt.Sprintf(`{"name":%q,"spend_limit_usd":"20"}`, name))
	id = str(a["id"])
	// Accounts from before the sign-in with HCB have an organization that
	// nobody connected.
	if _, err := e.store.Pool.Exec(e.t.Context(), "UPDATE accounts SET hcb_org_id = $2 WHERE id = $1", id, org); err != nil {
		e.t.Fatal(err)
	}
	return id, str(e.admin(201, "POST", "/accounts/"+id+"/keys", `{"name":"laptop"}`)["key"])
}

func (e *env) connect(path, body, user string) {
	e.t.Helper()
	b := e.operator(user)
	u, err := url.Parse(str(b.json(200, "POST", "/admin/api"+path, body)["url"]))
	if err != nil || u == nil {
		e.t.Fatal(err)
	}
	q := url.Values{"state": {u.Query().Get("state")}, "code": {e.hcb.Approve(user, u.Query().Get("scope"))}}
	if r := b.send("GET", "/oauth/hcb/callback?"+q.Encode(), ""); r.status != 200 {
		e.t.Fatalf("callback %d %s", r.status, r.body)
	}
}

func (e *env) balance(id string) string {
	e.t.Helper()
	return str(e.admin(200, "GET", "/accounts/"+id, "")["balance_usd"])
}

// The whole story: two accounts, one paid run, one free hit, one transfer.
func TestFromRequestToPayment(t *testing.T) {
	e := newEnv(t)
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "1.256"} }
	})
	alpha, alphaKey := e.account("Alpha", "child-one")
	beta, betaKey := e.account("Beta", "child-two")
	e.connect("/accounts/"+alpha+"/link", `{}`, "owner")
	e.connect("/connections/link", `{"purpose":"ledger"}`, "parent")

	const path = "/v2/acts/example~scraper/run-sync-get-dataset-items"
	first := e.proxy(alphaKey, "POST", path, `{"q":"private-input-example"}`)
	hit := e.proxy(betaKey, "POST", path, `{"q":"private-input-example"}`)
	if first.status != 201 || hit.status != 201 || hit.header.Get("X-Apify-Proxy-Cache") != "HIT" || hit.body != first.body {
		t.Fatalf("%+v\n%+v", first, hit)
	}
	e.eventually("the payment", func() bool { return len(e.hcb.Transfers()) == 1 && e.balance(alpha) == "0.006" })
	if x := e.hcb.Transfers()[0]; x.Cents != 125 || x.From != "org_child1" || x.To != "org_parent" {
		t.Errorf("%+v", x)
	}
	if got := e.balance(beta); got != "0" {
		t.Errorf("the free hit cost %s", got)
	}
	e.eventually("the savings", func() bool { return e.admin(200, "GET", "/accounts/"+beta, "")["saved_usd"] == "1.256" })
	overview := e.admin(200, "GET", "/overview", "")
	if overview["billing_enabled"] != true || len(overview["accounts"].([]any)) != 2 {
		t.Errorf("%v", overview)
	}
	if n := len(items(e.admin(200, "GET", "/accounts/"+alpha+"/ledger", ""))); n != 2 {
		t.Errorf("%d ledger entries", n)
	}
	for _, s := range []string{alphaKey, betaKey, fakeapify.Token, password, "private-input-example", "hcb-access", "hcb-refresh", fakehcb.ClientSecret, "state="} {
		if strings.Contains(e.logs.String(), s) {
			t.Errorf("%q is in the logs", s)
		}
	}
}

func TestRestartFinishesOpenWork(t *testing.T) {
	e := newEnv(t, "BILLING_RECONCILE_WINDOW", "50ms")
	alpha, key := e.account("Alpha", "child-one")
	e.connect("/accounts/"+alpha+"/link", `{}`, "owner")
	e.connect("/connections/link", `{"purpose":"ledger"}`, "parent")
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "2", Delay: -1} }
	})
	// The transfer happens but its answer is lost.
	e.hcb.Change(func() {
		e.hcb.AfterTransfer = func(w http.ResponseWriter) bool { fakehcb.Fail(w, 500, "internal_error"); return true }
	})
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != 201 {
		t.Fatal(r.body)
	}
	e.stop()
	e.apify.Finish(e.run().ID, "SUCCEEDED", "2")
	if _, err := e.store.Pool.Exec(t.Context(), "UPDATE runs SET check_at = now()"); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.eventually("the lost transfer to be found", func() bool { return len(e.hcb.Transfers()) == 1 && e.balance(alpha) == "0" })
	if n := e.hcb.Posts(); n != 1 {
		t.Errorf("%d transfers sent", n)
	}
}

func TestHealth(t *testing.T) {
	e := newEnv(t)
	for _, path := range []string{"/health", "/healthz"} {
		if r := e.send("GET", path, "", nil); r.status != 200 {
			t.Errorf("%s: %+v", path, r)
		}
	}
	e.stop()
	a, err := New(e.cfg, e.store, slog.New(slog.DiscardHandler))
	if err != nil || a == nil {
		t.Fatal(err)
	}
	e.store.Close()
	for _, path := range []string{"/health", "/healthz"} {
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 503 {
			t.Errorf("%s is healthy without a database: %d", path, w.Code)
		}
	}
}

func TestBillingOffNeverMovesMoney(t *testing.T) {
	e := newEnv(t, "BILLING_ENABLED", "false")
	alpha, key := e.account("Alpha", "child-one")
	e.connect("/accounts/"+alpha+"/link", `{}`, "owner")
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Cost: "3"} }
	})
	e.proxy(key, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", "{}")
	e.eventually("the cost", func() bool { return e.balance(alpha) == "3" })
	e.admin(409, "POST", "/sweep", "")
	time.Sleep(100 * time.Millisecond)
	if e.hcb.Posts() != 0 {
		t.Error("money moved while billing is off")
	}
}
