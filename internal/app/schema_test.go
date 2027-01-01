package app

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

// fits checks a value against the part of JSON Schema that Apify's schemas use.
// An unknown keyword is a failure, so that nothing passes unchecked.
func fits(schema map[string]any, v any, path string) []string {
	var wrong []string
	fail := func(format string, args ...any) { wrong = append(wrong, path+": "+fmt.Sprintf(format, args...)) }
	sub := func(x any, v any, path string) {
		m, ok := x.(map[string]any)
		if !ok {
			fail("bad schema %v", x)
			return
		}
		wrong = append(wrong, fits(m, v, path)...)
	}
	m, isObject := v.(map[string]any)
	list, isList := v.([]any)
	props, _ := schema["properties"].(map[string]any)
	for k, rule := range schema {
		switch k {
		case "description":
		case "type":
			_, isString := v.(string)
			_, isNumber := v.(float64)
			_, isBool := v.(bool)
			if ok := map[string]bool{"object": isObject, "array": isList, "string": isString, "number": isNumber, "boolean": isBool, "null": v == nil}[fmt.Sprint(rule)]; !ok {
				fail("%T is no %v", v, rule)
			}
		case "required":
			for _, name := range rule.([]any) {
				if _, ok := m[name.(string)]; isObject && !ok {
					fail("no %v", name)
				}
			}
		case "properties":
			for name, x := range props {
				if value, ok := m[name]; ok {
					sub(x, value, path+"."+name)
				}
			}
		case "additionalProperties":
			for name, value := range m {
				if props[name] == nil {
					sub(rule, value, path+"."+name)
				}
			}
		case "items":
			for i, value := range list {
				sub(rule, value, fmt.Sprintf("%s[%d]", path, i))
			}
		case "enum":
			if !slices.Contains(rule.([]any), v) {
				fail("%v is none of %v", v, rule)
			}
		case "anyOf":
			ok := false
			for _, x := range rule.([]any) {
				ok = ok || len(fits(x.(map[string]any), v, path)) == 0
			}
			if !ok {
				fail("%v fits no choice", v)
			}
		default:
			fail("unknown keyword %s", k)
		}
	}
	return wrong
}

func TestSchemaCheckFindsMistakes(t *testing.T) {
	s := object(t, `{"type":"object","properties":{"a":{"type":"string"},"n":{"anyOf":[{"type":"null"},{"type":"number"}]},"l":{"type":"array","items":{"type":"object","required":["id"]}}},"additionalProperties":{"type":"boolean"},"required":["a"]}`)
	for body, want := range map[string]bool{`{"a":"x","n":null,"l":[{"id":1}],"b":true}`: true, `{}`: false, `{"a":1}`: false, `{"a":null}`: false, `{"a":"x","n":"1"}`: false, `{"a":"x","l":[{}]}`: false, `{"a":"x","b":1}`: false} {
		if got := fits(s, object(t, body), "$"); (len(got) == 0) != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

// Clients made for Apify's own MCP server read these results, so they have its
// shapes. The schemas in the file are Apify's.
func TestToolResultsHaveApifysShapes(t *testing.T) {
	e := newEnv(t)
	raw, err := os.ReadFile("../mcp/upstream/output_schemas.json")
	if err != nil {
		t.Fatal(err)
	}
	upstream, published := map[string]map[string]any{}, map[string]map[string]any{}
	if err := json.Unmarshal(raw, &upstream); err != nil {
		t.Fatal(err)
	}
	for _, d := range items(map[string]any{"items": dig(e.rpc("", "tools/list", "{}"), "result", "tools")}) {
		if s, ok := d["outputSchema"].(map[string]any); ok {
			published[str(d["name"])] = s
		}
	}
	for name, s := range upstream {
		if published[name] == nil {
			t.Fatalf("%s publishes no schema", name)
		}
		if !reflect.DeepEqual(s["required"], published[name]["required"]) {
			t.Errorf("%s requires %v", name, published[name]["required"])
		}
		for k, v := range s["properties"].(map[string]any) {
			if !reflect.DeepEqual(v, dig(published[name], "properties", k)) {
				t.Errorf("%s.%s differs from Apify's", name, k)
			}
		}
	}
	e.apify.Change(func() {
		e.apify.Plan = func(_ string, body []byte) fakeapify.Outcome {
			if strings.Contains(string(body), "fail") {
				return fakeapify.Outcome{Status: "FAILED", Items: "[]"}
			}
			if strings.Contains(string(body), "slow") {
				return fakeapify.Outcome{Delay: -1}
			}
			return fakeapify.Outcome{Cost: "0.25", Items: `[{"title":"One","n":1},{"title":"Two","n":null},{}]`, Output: `{"value":"ok"}`}
		}
	})
	key := e.approved("org_child1", 10)
	seen := map[string]bool{}
	call := func(name, args string) map[string]any {
		t.Helper()
		r := e.rpc(key, "tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
		v, ok := dig(r, "result", "structuredContent").(map[string]any)
		if !ok {
			t.Fatalf("%s %s: %v", name, args, r)
		}
		seen[name] = true
		for _, s := range []map[string]any{upstream[name], published[name]} {
			if wrong := fits(s, v, "$"); len(wrong) > 0 {
				t.Errorf("%s %s: %v\n%v", name, args, wrong, v)
			}
		}
		// The text has the same data, for clients that read only that.
		first := str(items(map[string]any{"items": dig(r, "result", "content")})[0]["text"])
		if name != "get-actor-run-log" && !reflect.DeepEqual(object(t, first), v) {
			t.Errorf("%s: the text says %s", name, first)
		}
		if strings.Contains(fmt.Sprint(r), "signing-secret") || strings.Contains(fmt.Sprint(r), "api.example.com") {
			t.Errorf("%s reveals a signing key or a signed link", name)
		}
		return v
	}
	run := call("call-actor", `{"actor":"example/scraper","input":{}}`)
	id := str(run["runId"])
	set, kv := str(dig(run, "storages", "datasets", "default", "id")), str(dig(run, "storages", "keyValueStores", "default", "id"))
	if run["actorId"] != "actPublic1" || set == "" || set != run["defaultDatasetId"] || kv == "" || !strings.Contains(str(run["nextStep"]), set) {
		t.Errorf("%v", run)
	}
	if v := call("call-actor", `{"actor":"example/scraper","input":{}}`); v["fromCache"] != true {
		t.Errorf("%v", v)
	}
	slow := call("call-actor", `{"actor":"example/scraper","input":{"slow":1},"waitSecs":0}`)
	if slow["status"] != "RUNNING" || !strings.Contains(str(slow["nextStep"]), "get-actor-run with runId="+str(slow["runId"])) {
		t.Errorf("%v", slow)
	}
	call("get-actor-run", fmt.Sprintf(`{"runId":%q,"waitSecs":0}`, slow["runId"]))
	call("get-actor-run-list", `{}`) // one without an end
	if v := call("abort-actor-run", fmt.Sprintf(`{"runId":%q}`, slow["runId"])); v["status"] != "ABORTED" {
		t.Errorf("%v", v)
	}
	if v := call("call-actor", `{"actor":"example/scraper","input":{"fail":1}}`); v["status"] != "FAILED" || !strings.Contains(str(v["nextStep"]), "get-actor-run-log") {
		t.Errorf("%v", v)
	}
	call("get-actor-run", fmt.Sprintf(`{"runId":%q}`, id))
	if v := call("get-actor-run-list", `{"limit":1}`); v["total"] != 3.0 || v["count"] != 1.0 {
		t.Errorf("%v", v)
	}
	call("get-actor-run-log", fmt.Sprintf(`{"runId":%q}`, id))

	if v := call("get-dataset", fmt.Sprintf(`{"datasetId":%q}`, set)); v["schema"] != nil || fmt.Sprint(v["fields"]) != "[title meta.url tags]" {
		t.Errorf("%v", v)
	}
	for args, want := range map[string]string{
		fmt.Sprintf(`{"datasetId":%q}`, set): "3 3 0 20 last page", fmt.Sprintf(`{"runId":%q,"limit":2}`, id): "2 3 0 2 more items remain",
		fmt.Sprintf(`{"runId":%q,"limit":2,"offset":2}`, id): "1 3 2 2 last page", fmt.Sprintf(`{"datasetId":%q,"offset":9}`, set): "0 3 9 20 past the end",
	} {
		v := call("get-dataset-items", args)
		got := fmt.Sprint(v["itemCount"], " ", v["totalItemCount"], " ", v["offset"], " ", v["limit"], " ", v["summary"])
		numbers, words, _ := strings.Cut(strings.Replace(want, " ", "_", 3), " ")
		if v["datasetId"] != set || !strings.HasPrefix(got, strings.ReplaceAll(numbers, "_", " ")) || !strings.Contains(got, words) {
			t.Errorf("%s: %s, want %s", args, got, want)
		}
	}
	call("get-dataset-list", `{}`)
	e.proxy(key, "POST", "/v2/datasets?name=named-example", "")
	e.proxy(key, "POST", "/v2/key-value-stores?name=named-example", "")
	if v := call("get-dataset-list", `{"limit":1}`); v["total"] != 1.0 || v["summary"] != "Listed 1 of 1 named datasets." {
		t.Errorf("%v", v)
	}
	if v := call("get-dataset-list", `{"limit":1,"unnamed":true}`); v["total"] != 4.0 || !strings.Contains(str(v["nextStep"]), "offset=1") {
		t.Errorf("%v", v)
	}
	call("get-key-value-store-list", `{"unnamed":true}`)
	call("get-key-value-store", fmt.Sprintf(`{"keyValueStoreId":%q}`, kv))
	if v := call("get-key-value-store-keys", fmt.Sprintf(`{"runId":%q,"limit":1}`, id)); v["keyValueStoreId"] != kv || v["isTruncated"] != true || v["nextExclusiveStartKey"] != "INPUT" {
		t.Errorf("%v", v)
	}
	if v := call("get-key-value-store-keys", fmt.Sprintf(`{"keyValueStoreId":%q,"exclusiveStartKey":"INPUT"}`, kv)); v["count"] != 1.0 || v["isTruncated"] != false || v["nextExclusiveStartKey"] != nil {
		t.Errorf("%v", v)
	}
	if v := call("get-key-value-store-record", fmt.Sprintf(`{"runId":%q,"recordKey":"OUTPUT"}`, id)); v["keyValueStoreId"] != kv || dig(v, "value", "value") != "ok" || !strings.Contains(str(v["contentType"]), "application/json") {
		t.Errorf("%v", v)
	}
	if v := call("get-key-value-store-record", fmt.Sprintf(`{"keyValueStoreId":%q,"recordKey":"NONE"}`, kv)); v["value"] != nil || v["summary"] != "No record named 'NONE' in this store." {
		t.Errorf("%v", v)
	}
	for name := range upstream {
		if !seen[name] {
			t.Errorf("%s was not checked", name)
		}
	}
	// Whoever may not read the store learns nothing about its records.
	other := e.approved("org_child1", 10)
	for _, record := range []string{"OUTPUT", "NONE"} {
		e.refused(other, "get-key-value-store-record", fmt.Sprintf(`{"keyValueStoreId":%q,"recordKey":%q}`, kv, record), "not found")
		e.refused(other, "get-key-value-store-record", fmt.Sprintf(`{"runId":%q,"recordKey":%q}`, id, record), "not found")
	}
}
