package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

func (e *env) post(body string, headers ...string) reply {
	e.t.Helper()
	return e.send("POST", "/mcp", body, func(r *http.Request) {
		r.Header.Set("Accept", "application/json, text/event-stream")
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
	})
}

// reached counts the requests to Apify apart from the background job's.
func (e *env) reached() int {
	n := 0
	for _, r := range e.apify.Requests() {
		if r.Path != "/v2/actor-runs" {
			n++
		}
	}
	return n
}

func dig(v any, path ...string) any {
	for _, k := range path {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

func TestMCPWithInitialize(t *testing.T) {
	e := newEnv(t)
	for asked, want := range map[string]string{"2025-11-25": "2025-11-25", "2025-06-18": "2025-06-18", "2025-03-26": "2025-03-26", "2024-11-05": "2025-11-25", "2099-01-01": "2025-11-25"} {
		r := e.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":%q,"capabilities":{},"clientInfo":{"name":"example","version":"1"}}}`, asked))
		v := object(t, r.body)
		if r.status != 200 || v["id"] != "a" || dig(v, "result", "protocolVersion") != want || dig(v, "result", "serverInfo", "name") != "apify-proxy" || dig(v, "result", "capabilities", "tools") == nil {
			t.Errorf("%s: %d %s", asked, r.status, r.body)
		}
	}
	if r := e.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "MCP-Protocol-Version", "2025-11-25"); r.status != 202 || r.body != "" {
		t.Errorf("%d %q", r.status, r.body)
	}
	if r := e.post(`{"jsonrpc":"2.0","id":2,"method":"ping"}`); r.status != 200 || !strings.Contains(r.body, `"result":{}`) {
		t.Errorf("%d %s", r.status, r.body)
	}
	if r := e.post(`{"jsonrpc":"2.0","id":2,"method":"ping"}`, "MCP-Protocol-Version", "1999-01-01"); r.status != 400 {
		t.Errorf("%d", r.status)
	}
	r := e.post(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"none"}]`)
	if r.status != 200 || strings.Count(r.body, `"jsonrpc"`) != 2 || !strings.Contains(r.body, "-32601") {
		t.Errorf("batch: %d %s", r.status, r.body)
	}
	if r := e.post(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "MCP-Protocol-Version", "2025-11-25"); r.status != 400 {
		t.Errorf("batch in a later revision: %d", r.status)
	}
	for body, code := range map[string]string{`{`: "-32700", `[]`: "-32600", `{"id":1,"method":"ping"}`: "-32600", `{"jsonrpc":"2.0","id":null,"method":"ping"}`: "-32600", `{"jsonrpc":"2.0","id":{},"method":"ping"}`: "-32600",
		`{"jsonrpc":"2.0","id":1}`: "-32600", `{"jsonrpc":"2.0","id":1,"method":"none"}`: "-32601", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`: "-32602",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"none"}}`: "-32602", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":3}`: "-32602",
		`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`: "-32601"} {
		if r := e.post(body); !strings.Contains(r.body, code) || r.status >= 500 {
			t.Errorf("%s: %d %s", body, r.status, r.body)
		}
	}
	for _, method := range []string{"GET", "DELETE"} {
		if r := e.send(method, "/mcp", "", nil); r.status != 405 || r.header.Get("Allow") == "" {
			t.Errorf("%s: %d", method, r.status)
		}
	}
	if r := e.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Content-Type", "text/plain"); r.status != 415 {
		t.Errorf("%d", r.status)
	}
	if r := e.post(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("x", 70_000) + `"}}`); r.status != 413 {
		t.Errorf("%d", r.status)
	}
}

func TestMCPWithoutInitialize(t *testing.T) {
	e := newEnv(t)
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	ask := func(method, name, params string, more ...string) reply {
		if params != "" {
			params += ","
		}
		h := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", method}
		if name != "" {
			h = append(h, "Mcp-Name", name)
		}
		return e.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{%s%s}}`, method, params, meta), append(h, more...)...)
	}
	r := ask("server/discover", "", "")
	v := object(t, r.body)
	if r.status != 200 || dig(v, "result", "resultType") != "complete" || !strings.Contains(r.body, `"supportedVersions":["2026-07-28",`) || dig(v, "result", "capabilities", "extensions", "io.modelcontextprotocol/ui") == nil {
		t.Errorf("%d %s", r.status, r.body)
	}
	if r := ask("tools/list", "", ""); r.status != 200 || dig(object(t, r.body), "result", "ttlMs") == nil {
		t.Errorf("%d %s", r.status, r.body)
	}
	if r := ask("tools/call", "get_token_status", `"name":"get_token_status"`); r.status != 200 || dig(object(t, r.body), "result", "resultType") != "complete" {
		t.Errorf("%d %s", r.status, r.body)
	}
	const uri = "ui://apify-proxy/token-request.html"
	if r := ask("resources/read", "=?base64?dWk6Ly9hcGlmeS1wcm94eS90b2tlbi1yZXF1ZXN0Lmh0bWw=?=", `"uri":"`+uri+`"`); r.status != 200 {
		t.Errorf("%d %s", r.status, r.body)
	}
	for name, c := range map[string]struct {
		r      reply
		status int
		code   string
	}{
		"initialize":     {ask("ping", "", ""), 404, "-32601"},
		"other method":   {ask("tools/list", "", "", "Mcp-Method", "ping"), 400, "-32020"},
		"other name":     {ask("tools/call", "search-actors", `"name":"call-actor"`), 400, "-32020"},
		"no name header": {ask("tools/call", "", `"name":"call-actor"`), 400, "-32020"},
		"other version":  {ask("tools/list", "", "", "MCP-Protocol-Version", "2099-01-01"), 400, "-32022"},
		"no meta":        {e.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "tools/list"), 400, "-32602"},
		"no resource":    {ask("resources/read", "ui://x", `"uri":"ui://x"`), 404, "-32602"},
	} {
		if c.r.status != c.status || !strings.Contains(c.r.body, c.code) {
			t.Errorf("%s: %d %s", name, c.r.status, c.r.body)
		}
	}
}

func TestMCPOrigins(t *testing.T) {
	e := newEnv(t, "MCP_ALLOWED_ORIGINS", "https://app.example.com")
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for origin, status := range map[string]int{"https://proxy.example.com": 200, "https://app.example.com": 200, "https://evil.example.com": 403, "null": 403, "https://proxy.example.com.evil.example.com": 403, "http://proxy.example.com": 403} {
		r := e.post(ping, "Origin", origin)
		if r.status != status || (status == 200) != (r.header.Get("Access-Control-Allow-Origin") == origin) {
			t.Errorf("%s: %d %q", origin, r.status, r.header.Get("Access-Control-Allow-Origin"))
		}
	}
	if r := e.send("OPTIONS", "/mcp", "", func(r *http.Request) { r.Header.Set("Origin", "https://app.example.com") }); r.status != 204 || !strings.Contains(r.header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("%d %v", r.status, r.header)
	}
}

func TestMCPToolsAndApp(t *testing.T) {
	e := newEnv(t)
	list := items(map[string]any{"items": dig(e.rpc("", "tools/list", "{}"), "result", "tools")})
	tools := map[string]map[string]any{}
	for _, d := range list {
		tools[str(d["name"])] = d
		if dig(d, "inputSchema", "type") != "object" || str(d["description"]) == "" {
			t.Errorf("%v", d)
		}
	}
	for _, name := range []string{"request_token", "check_token_request", "get_token_status", "open_token_request_form", "call-actor", "get-actor-run", "get-actor-run-list", "get-actor-run-log", "abort-actor-run",
		"get-dataset", "get-dataset-items", "get-dataset-list", "get-key-value-store", "get-key-value-store-keys", "get-key-value-store-record", "get-key-value-store-list",
		"search-actors", "fetch-actor-details", "search-apify-docs", "fetch-apify-docs"} {
		if tools[name] == nil {
			t.Errorf("%s is missing", name)
		}
	}
	if len(list) != 23 || tools["apify-api-write"] != nil {
		t.Errorf("%d tools", len(list))
	}
	if d := tools["search-actors"]; dig(d, "inputSchema", "properties", "token") == nil || dig(d, "inputSchema", "properties", "keywords") == nil || d["_meta"] != nil {
		t.Errorf("%v", d)
	}
	const uri = "ui://apify-proxy/token-request.html"
	if dig(tools["request_token"], "_meta", "ui", "resourceUri") != uri {
		t.Error("request_token opens no app")
	}
	for _, name := range []string{"app_get_request", "app_list_organizations", "app_decide_request"} {
		if v, _ := json.Marshal(dig(tools[name], "_meta", "ui", "visibility")); string(v) != `["app"]` {
			t.Errorf("%s is visible to %s", name, v)
		}
	}
	res := e.rpc("", "resources/read", `{"uri":"`+uri+`"}`)
	c := items(map[string]any{"items": dig(res, "result", "contents")})
	if len(c) != 1 || c[0]["mimeType"] != "text/html;profile=mcp-app" || c[0]["uri"] != uri || dig(c[0], "_meta", "ui", "csp") == nil {
		t.Fatalf("%v", res)
	}
	page := str(c[0]["text"])
	if !strings.HasPrefix(page, "<!doctype html>") || !strings.Contains(page, `data-host="mcp"`) || strings.Contains(page, "/approve/assets") || strings.Count(page, "</script>") != 1 || strings.Contains(page, "innerHTML") {
		t.Error("the app is not one plain document")
	}
	if v := e.rpc("", "resources/list", "{}"); !strings.Contains(fmt.Sprint(v), uri) {
		t.Errorf("%v", v)
	}
	// Apify's server would fetch this with its token.
	if v := e.rpc("", "resources/read", `{"uri":"https://api.apify.com/v2/datasets/x/items"}`); dig(v, "error", "code") != -32002.0 || e.reached() != 0 {
		t.Errorf("%v", v)
	}
}

// Nobody gets anything from Apify without a working token.
func TestApifyToolsNeedAToken(t *testing.T) {
	e := newEnv(t)
	id, key := e.account("Alpha", "child-one")
	e.rpc("", "tools/list", "{}")
	before := len(e.mcp.Requests())
	revoked := str(e.admin(201, "POST", "/accounts/"+id+"/keys", `{"name":"old"}`)["key"])
	e.admin(200, "DELETE", "/keys/"+str(items(e.admin(200, "GET", "/accounts/"+id+"/keys", ""))[0]["id"]), "")
	calls := map[string]string{"call-actor": `{"actor":"example/scraper","input":{}%s}`, "get-actor-run": `{"runId":"x"%s}`, "get-actor-run-list": `{"limit":1%s}`, "get-actor-run-log": `{"runId":"x"%s}`, "abort-actor-run": `{"runId":"x"%s}`,
		"get-dataset": `{"datasetId":"x"%s}`, "get-dataset-items": `{"datasetId":"x"%s}`, "get-dataset-list": `{"limit":1%s}`, "get-key-value-store": `{"keyValueStoreId":"x"%s}`, "get-key-value-store-keys": `{"runId":"x"%s}`,
		"get-key-value-store-record": `{"runId":"x","recordKey":"OUTPUT"%s}`, "get-key-value-store-list": `{"limit":1%s}`,
		"search-actors": `{"keywords":"x"%s}`, "fetch-actor-details": `{"actor":"x"%s}`, "search-apify-docs": `{"query":"x"%s}`, "fetch-apify-docs": `{"url":"x"%s}`}
	for name, args := range calls {
		e.refused("", name, fmt.Sprintf(args, ""), "request_token")
		e.refused("apx_forged", name, fmt.Sprintf(args, ""), "not valid")
		e.refused(revoked, name, fmt.Sprintf(args, ""), "revoked")
		e.refused(key, name, fmt.Sprintf(args, `,"token":"apx_forged"`), "not valid")
		e.refused("", name, fmt.Sprintf(args, fmt.Sprintf(`,"token":%q`, fakeapify.Token)), "not valid")
	}
	if e.reached() != 0 || len(e.mcp.Requests()) != before {
		t.Error("something reached Apify")
	}
}

func TestDiscoveryGoesToApifyWithoutTokens(t *testing.T) {
	e := newEnv(t)
	_, key := e.account("Alpha", "child-one")
	v := e.must(key, "search-actors", `{"keywords":"example","token":"`+key+`"}`)
	if v["tool"] != "search-actors" {
		t.Errorf("%v", v)
	}
	e.rpc("", "tools/list", "{}")
	e.rpc("", "tools/list", "{}")
	all := e.mcp.Requests()
	if len(all) != 2 { // one call, and one list for everybody
		t.Errorf("%d requests", len(all))
	}
	for _, r := range all {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || strings.Contains(r.Body+r.Query, "apx_") || strings.Contains(r.Body+r.Query, fakeapify.Token) || strings.Contains(r.Query, "token") {
			t.Errorf("a token went to the MCP server: %+v", r)
		}
	}
	// The server hides what only it can do, and its failures are no secret.
	if v := e.rpc(key, "tools/call", `{"name":"apify-api-write","arguments":{"path":"x"}}`); dig(v, "error", "code") != -32602.0 {
		t.Errorf("%v", v)
	}
	for name, f := range map[string]func(w http.ResponseWriter){
		"down": func(w http.ResponseWriter) { w.WriteHeader(503) }, "not JSON": func(w http.ResponseWriter) { _, _ = w.Write([]byte("<html>")) },
		"error": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"internal-detail-example"}}`))
		},
		"empty stream": func(w http.ResponseWriter) { w.Header().Set("Content-Type", "text/event-stream") },
	} {
		e.mcp.Change(func() { e.mcp.Intercept = func(w http.ResponseWriter, _ string) bool { f(w); return true } })
		v, ok := e.tool(key, "search-actors", `{"keywords":"x"}`)
		if ok || strings.Contains(fmt.Sprint(v), "internal-detail") || !strings.Contains(fmt.Sprint(v), "try again") {
			t.Errorf("%s: %v", name, v)
		}
	}
}

func TestToolListWorksWithoutApify(t *testing.T) {
	e := newEnv(t)
	e.mcp.Change(func() {
		e.mcp.Intercept = func(w http.ResponseWriter, _ string) bool { w.WriteHeader(503); return true }
	})
	if v := e.rpc("", "tools/list", "{}"); !strings.Contains(fmt.Sprint(v), "request_token") || strings.Contains(fmt.Sprint(v), "search-actors") {
		t.Errorf("%v", v)
	}
}

// Runs and data of others do not exist for a caller, whoever they are.
func TestMCPIsolation(t *testing.T) {
	e := newEnv(t)
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome {
			return fakeapify.Outcome{Items: `[{"secret":"alpha-data-example"}]`, Output: `{"out":"alpha-data-example"}`, Cost: "0.5"}
		}
	})
	alpha, alphaKey := e.account("Alpha", "child-one")
	_, betaKey := e.account("Beta", "child-two")
	run := e.must(alphaKey, "call-actor", `{"actor":"example/scraper","input":{"q":1},"waitSecs":5}`)
	id, dataset, kv := str(run["runId"]), str(run["defaultDatasetId"]), str(run["defaultKeyValueStoreId"])
	if run["status"] != "SUCCEEDED" || id == "" || dataset == "" || kv == "" {
		t.Fatalf("%v", run)
	}
	// A run of the shared account that nobody started here.
	foreign := e.apify.Start("actPublic1", "", "0.01")
	shared := e.apify.AddStorage("dataset", "internal", time.Now().Add(-time.Hour))
	reads := map[string]string{
		"get-actor-run": fmt.Sprintf(`{"runId":%q,"waitSecs":0}`, id), "get-actor-run-log": fmt.Sprintf(`{"runId":%q}`, id),
		"get-dataset": fmt.Sprintf(`{"datasetId":%q}`, dataset), "get-dataset-items": fmt.Sprintf(`{"datasetId":%q}`, dataset),
		"get-key-value-store": fmt.Sprintf(`{"keyValueStoreId":%q}`, kv), "get-key-value-store-keys": fmt.Sprintf(`{"keyValueStoreId":%q}`, kv),
		"get-key-value-store-record": fmt.Sprintf(`{"keyValueStoreId":%q,"recordKey":"OUTPUT"}`, kv),
	}
	for name, args := range reads {
		e.must(alphaKey, name, args)
		e.refused(betaKey, name, args, "not found")
	}
	e.refused(betaKey, "get-dataset-items", fmt.Sprintf(`{"runId":%q}`, id), "not found")
	e.refused(betaKey, "abort-actor-run", fmt.Sprintf(`{"runId":%q}`, id), "not found")
	for _, key := range []string{alphaKey, betaKey} {
		e.refused(key, "get-actor-run", fmt.Sprintf(`{"runId":%q}`, foreign), "not found")
		e.refused(key, "abort-actor-run", fmt.Sprintf(`{"runId":%q}`, foreign), "not found")
		e.refused(key, "get-dataset", fmt.Sprintf(`{"datasetId":%q}`, shared), "not found")
		e.refused(key, "call-actor", `{"actor":"shared/private","input":{}}`, "not found")
		// Paths cannot be climbed.
		for _, bad := range []string{"../users/me", "x/../../users/me", "x?token=1", "%2e%2e"} {
			if v, ok := e.tool(key, "get-dataset", fmt.Sprintf(`{"datasetId":%q}`, bad)); ok {
				t.Errorf("%s: %v", bad, v)
			}
		}
	}
	if v := e.must(betaKey, "get-actor-run-list", `{}`); v["total"] != 0.0 {
		t.Errorf("%v", v)
	}
	if v := e.must(alphaKey, "get-actor-run-list", `{"actorId":"example/scraper","status":"SUCCEEDED"}`); v["total"] != 1.0 {
		t.Errorf("%v", v)
	}
	got := e.must(alphaKey, "get-dataset-items", fmt.Sprintf(`{"runId":%q}`, id))
	if !strings.Contains(fmt.Sprint(got["items"]), "alpha-data-example") || got["itemCount"] != 1.0 {
		t.Errorf("%v", got)
	}
	if v := e.must(alphaKey, "get-key-value-store-record", fmt.Sprintf(`{"runId":%q,"recordKey":"OUTPUT"}`, id)); dig(v, "value", "out") != "alpha-data-example" {
		t.Errorf("%v", v)
	}
	// Metering is the one of the API.
	e.eventually("the bill", func() bool { return e.balance(alpha) == "0.5" })
	// An equal call of another account shares the result for free, as in the API.
	hit := e.must(betaKey, "call-actor", `{"actor":"example/scraper","input":{"q":1}}`)
	if hit["fromCache"] != true || len(e.apify.Runs()) != 2 {
		t.Errorf("%v", hit)
	}
	if v := e.must(betaKey, "call-actor", `{"actor":"example/scraper","input":{"q":1},"noCache":true}`); v["fromCache"] != nil || v["runId"] == hit["runId"] {
		t.Errorf("%v", v)
	}
}

func TestCallActorLimits(t *testing.T) {
	e := newEnv(t)
	id, _ := e.account("Alpha", "child-one")
	key := str(e.admin(201, "POST", "/accounts/"+id+"/keys", `{"name":"small","max_limit_usd":"3","per_run_limit_usd":2}`)["key"])
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	})
	charge := func(args string) string {
		t.Helper()
		e.must(key, "call-actor", args)
		all := e.apify.Runs()
		return all[len(all)-1].MaxCharge
	}
	if got := charge(`{"actor":"example/scraper","input":{"n":1},"waitSecs":0,"callOptions":{"maxTotalChargeUsd":1000,"memory":256}}`); got != "2" {
		t.Errorf("the client raised its limit to %s", got)
	}
	if got := charge(`{"actor":"example/scraper","input":{"n":2},"waitSecs":0,"callOptions":{"maxTotalChargeUsd":0.5}}`); got != "0.5" {
		t.Errorf("%s", got)
	}
	if got := charge(`{"actor":"example/scraper","input":{"n":3},"waitSecs":0}`); got != "0.5" {
		t.Errorf("the token's limit leaves %s", got)
	}
	e.refused(key, "call-actor", `{"actor":"example/scraper","input":{"n":4},"waitSecs":0}`, "402")
	status := e.must("", "get_token_status", fmt.Sprintf(`{"token":%q}`, key))
	if status["held_usd"] != "3" || status["spent_usd"] != "0" || status["remaining_usd"] != "0" {
		t.Errorf("%v", status)
	}
	for _, bad := range []string{`{"actor":"example/scraper"}`, `{"input":{}}`, `{"actor":"example/scraper","input":[1]}`, `{"actor":"example/scraper","input":"x"}`, `{"actor":"example/scraper","input":{},"maxTotalChargeUsd":1}`,
		`{"actor":"example/scraper","input":{},"callOptions":{"maxTotalCharge":1}}`, `{"actor":"example/scraper","input":{},"callOptions":{"maxTotalChargeUsd":-1}}`} {
		if v, ok := e.tool(key, "call-actor", bad); ok {
			t.Errorf("%s: %v", bad, v)
		}
	}
	for _, bad := range []string{`{}`, `{"runId":"a","datasetId":"b"}`} {
		e.refused(key, "get-dataset-items", bad, "either")
	}
}

func TestLargeAndStrangeResults(t *testing.T) {
	e := newEnv(t)
	_, key := e.account("Alpha", "child-one")
	id := str(e.must(key, "call-actor", `{"actor":"example/scraper","input":{}}`)["runId"])
	intercept := func(path string, f func(w http.ResponseWriter)) {
		e.apify.Change(func() {
			e.apify.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if strings.Contains(r.URL.Path, path) {
					f(w)
					return true
				}
				return false
			}
		})
	}
	intercept("/items", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`["` + strings.Repeat("x", 2<<20) + `"]`))
	})
	e.refused(key, "get-dataset-items", fmt.Sprintf(`{"runId":%q}`, id), "too large")
	intercept("/items", func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`[{"a":`))
	})
	if v, ok := e.tool(key, "get-dataset-items", fmt.Sprintf(`{"runId":%q}`, id)); ok {
		t.Errorf("half an answer: %v", v)
	}
	intercept("/log", func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(strings.Repeat("line\n", 300_000) + "the end\n"))
	})
	if v := e.must(key, "get-actor-run-log", fmt.Sprintf(`{"runId":%q,"lines":2}`, id)); v["log"] != "line\nthe end" {
		t.Errorf("%.200v", v)
	}
	intercept("/records/", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{1, 2, 3})
	})
	v := e.rpc(key, "tools/call", fmt.Sprintf(`{"name":"get-key-value-store-record","arguments":{"runId":%q,"recordKey":"shot"}}`, id))
	c := items(map[string]any{"items": dig(v, "result", "content")})
	if len(c) != 3 || c[1]["type"] != "image" || c[1]["data"] != "AQID" || dig(v, "result", "structuredContent", "value") != "<binary image/png, 3 bytes>" {
		t.Errorf("%v", v)
	}
	intercept("/records/", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write([]byte{0xff, 0xfe, 3})
	})
	v = e.rpc(key, "tools/call", fmt.Sprintf(`{"name":"get-key-value-store-record","arguments":{"runId":%q,"recordKey":"x"}}`, id))
	if c := items(map[string]any{"items": dig(v, "result", "content")}); len(c) != 3 || c[1]["type"] != "resource" || dig(c[1], "resource", "blob") != "//4D" || strings.Contains(fmt.Sprint(c[1]), e.apify.URL) {
		t.Errorf("%v", v)
	}
	if !slices.ContainsFunc(e.apify.Requests(), func(r fakeapify.Request) bool { return strings.HasSuffix(r.Path, "/records/shot") }) {
		t.Error("the record was not read")
	}
}
