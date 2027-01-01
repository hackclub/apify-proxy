package app

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

// wantTokens checks the token of every request that Apify got, and that the
// requests in seen, written as "METHOD path" with "*" for an ID, were there.
func (e *env) wantTokens(start string, seen ...string) {
	e.t.Helper()
	got := map[string]bool{}
	for _, r := range e.apify.Requests() {
		want := fakeapify.Token
		if fakeapify.StartsRun(r.Method, r.Path) {
			want = start
		}
		if r.Auth != "Bearer "+want {
			e.t.Errorf("%s %s was sent with %q, want the token %q", r.Method, r.Path, r.Auth, want)
		}
		seg := strings.Split(r.Path, "/")
		if len(seg) > 3 {
			seg[3] = "*"
		}
		if len(seg) > 5 && seg[4] == "records" {
			seg[5] = "*"
		}
		got[r.Method+" "+strings.Join(seg, "/")] = true
	}
	for _, s := range seen {
		if !got[s] {
			e.t.Errorf("Apify never got %s", s)
		}
	}
}

// everything uses each way to start a run and each other kind of request.
func (e *env) everything() {
	e.t.Helper()
	account, key := e.account("Alpha", "child-one")
	for _, resource := range []string{`{"kind":"actor","resource":"shared~private"}`, `{"kind":"task","resource":"shared~saved"}`} {
		e.admin(201, "POST", "/accounts/"+account+"/grants", resource)
	}
	n := 0
	do := func(status int, method, path string) reply {
		e.t.Helper()
		n++
		body := ""
		if method != "GET" && method != "DELETE" {
			body = fmt.Sprintf(`{"n":%d}`, n)
		}
		r := e.proxy(key, method, path, body)
		if r.status != status {
			e.t.Errorf("%s %s = %d %s, want %d", method, path, r.status, r.body, status)
		}
		return r
	}
	// Starts.
	for _, of := range []string{"/v2/acts/actPublic1", "/v2/actors/shared~private", "/v2/actor-tasks/task1"} {
		do(201, "POST", of+"/runs")
		do(201, "POST", of+"/runs?waitForFinish=5")
		for _, sync := range []string{"/run-sync", "/run-sync-get-dataset-items"} {
			do(201, "POST", of+sync)
			do(201, "GET", of+sync)
		}
	}
	if v := e.must(key, "call-actor", `{"actor":"example/scraper","input":{"by":"mcp"}}`); str(v["runId"]) == "" {
		e.t.Errorf("%v", v)
	}
	// A run that goes on, changes, ends and goes on again.
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	run := str(e.data(do(201, "POST", "/v2/acts/actPublic1/runs"))["id"])
	path := "/v2/actor-runs/" + run
	do(200, "GET", path)
	do(200, "GET", path+"/log")
	do(200, "POST", path+"/reboot")
	do(200, "POST", path+"/metamorph?targetActorId=actPublic2")
	do(200, "POST", path+"/abort")
	do(200, "POST", path+"/resurrect")
	do(200, "POST", path+"/abort")
	do(200, "GET", path+"/dataset/items")
	do(200, "GET", path+"/key-value-store/records/INPUT")
	do(200, "GET", "/v2/acts/actPublic1")
	// Storages.
	for _, kind := range []string{"datasets", "key-value-stores", "request-queues"} {
		id := str(e.data(do(201, "POST", "/v2/"+kind+"?name=example-"+kind))["id"])
		do(200, "GET", "/v2/"+kind+"/"+id)
		if kind == "key-value-stores" {
			do(201, "PUT", "/v2/"+kind+"/"+id+"/records/example")
		}
		do(204, "DELETE", "/v2/"+kind+"/"+id)
	}
}

var everyKind = []string{
	"POST /v2/actors/*/runs", "POST /v2/actor-tasks/*/runs",
	"GET /v2/actors/*", "GET /v2/actor-tasks/*", "GET /v2/users/*",
	"GET /v2/actor-runs", "GET /v2/actor-runs/*", "POST /v2/actor-runs/*/abort",
	"POST /v2/actor-runs/*/reboot", "POST /v2/actor-runs/*/metamorph", "POST /v2/actor-runs/*/resurrect",
	"GET /v2/datasets/*/items", "GET /v2/key-value-stores/*/records/*", "PUT /v2/key-value-stores/*/records/*",
	"POST /v2/datasets", "POST /v2/key-value-stores", "POST /v2/request-queues", "DELETE /v2/datasets/*",
}

func TestRunTokenOnlyStartsRuns(t *testing.T) {
	e := newEnv(t, "DEFAULT_RUN_MAX_USD", "0.5", "APIFY_RUN_TOKEN", " "+fakeapify.RunToken+"\n")
	e.apify.Change(func() { e.apify.TwoTokens = true })
	e.everything()
	// The background jobs read the costs and look for other runs.
	e.eventually("the costs", func() bool {
		// Three waited, nine were sync (each second GET shares the result of the
		// first) and one came through MCP. The proxy reads the others again only
		// after pollEvery.
		var read int
		err := e.store.Pool.QueryRow(t.Context(), "SELECT count(*) FROM runs WHERE cost_micros = 10000").Scan(&read)
		return err == nil && read >= 13
	})
	e.wantTokens(fakeapify.RunToken, everyKind...)
	for _, s := range []string{fakeapify.Token, fakeapify.RunToken} {
		if strings.Contains(e.logs.String(), s) {
			t.Errorf("%q is in the logs", s)
		}
	}
}

// Without the setting one token does everything, as before.
func TestWithoutRunTokenNothingChanges(t *testing.T) {
	for name, vars := range map[string][]string{"unset": nil, "empty": {"APIFY_RUN_TOKEN", ""}, "blank": {"APIFY_RUN_TOKEN", " \t\n"}, "the same": {"APIFY_RUN_TOKEN", fakeapify.Token}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, append(vars, "DEFAULT_RUN_MAX_USD", "0.5")...)
			e.everything()
			e.wantTokens(fakeapify.Token, everyKind...)
		})
	}
}

// Apify refuses some starts because of the run token. The caller gets Apify's
// answer, nothing stays reserved, and no other token is tried.
func TestRefusedRunTokenDoesNotFallBack(t *testing.T) {
	for kind, status := range map[string]int{"actor-restricted-access-permission-mode-not-supported": 400, "insufficient-permissions": 403, "user-or-token-not-found": 401} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t, "APIFY_RUN_TOKEN", fakeapify.RunToken)
			_, key := e.account("Alpha", "child-one")
			e.apify.Change(func() {
				e.apify.TwoTokens = true
				e.apify.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
					if fakeapify.StartsRun(r.Method, r.URL.Path) {
						fakeapify.Fail(w, status, kind)
						return true
					}
					return false
				}
			})
			if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != status || !strings.Contains(r.body, kind) {
				t.Errorf("%d %s", r.status, r.body)
			}
			var state string
			if err := e.store.Pool.QueryRow(t.Context(), "SELECT state FROM runs").Scan(&state); err != nil || state != "start_failed" {
				t.Errorf("%q %v", state, err)
			}
			starts := 0
			for _, r := range e.apify.Requests() {
				if fakeapify.StartsRun(r.Method, r.Path) {
					starts++
				}
			}
			if starts != 1 {
				t.Errorf("%d starts were sent", starts)
			}
			e.wantTokens(fakeapify.RunToken)
		})
	}
}

// A start whose answer was lost is found again with the main token.
func TestLostStartWithRunTokenIsReconciled(t *testing.T) {
	e := newEnv(t, "APIFY_RUN_TOKEN", fakeapify.RunToken)
	_, key := e.account("Alpha", "child-one")
	e.apify.Change(func() {
		e.apify.TwoTokens = true
		e.apify.AfterStart = func(w http.ResponseWriter, _ *fakeapify.Run) bool {
			fakeapify.Fail(w, 500, "internal-error")
			return true
		}
	})
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != 500 {
		t.Errorf("%d %s", r.status, r.body)
	}
	e.eventually("the run and its cost", func() bool {
		var n int
		err := e.store.Pool.QueryRow(t.Context(), "SELECT count(*) FROM runs WHERE apify_run_id = $1 AND cost_micros = 10000", e.run().ID).Scan(&n)
		return err == nil && n == 1
	})
	if n := len(e.apify.Runs()); n != 1 {
		t.Errorf("%d runs", n)
	}
	e.wantTokens(fakeapify.RunToken, "POST /v2/actors/*/runs", "GET /v2/actor-runs", "GET /v2/actor-runs/*")
}

func TestRunTokenIsRedacted(t *testing.T) {
	e := newEnv(t, "APIFY_RUN_TOKEN", fakeapify.RunToken)
	e.logger().Warn("example "+fakeapify.RunToken, "err", fmt.Errorf("sent %s", fakeapify.RunToken))
	if s := e.logs.String(); strings.Contains(s, fakeapify.RunToken) || !strings.Contains(s, "sent [redacted]") {
		t.Errorf("%s", s)
	}
}
