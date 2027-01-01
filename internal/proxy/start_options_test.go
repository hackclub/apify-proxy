package proxy

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// startVariant is one way to start an Actor or a task.
type startVariant struct{ method, prefix, op string }

func (v startVariant) path() string { return v.prefix + "/" + v.op }

func startVariants() []startVariant {
	var out []startVariant
	for _, prefix := range []string{"/v2/actors/actPublic1", "/v2/acts/actPublic1", "/v2/actor-tasks/task1"} {
		out = append(out, startVariant{"POST", prefix, "runs"})
		for _, op := range []string{"run-sync", "run-sync-get-dataset-items"} {
			out = append(out, startVariant{"GET", prefix, op}, startVariant{"POST", prefix, op})
		}
	}
	return out
}

// starter is a caller who may also start the task.
func (e *env) starter() *caller {
	e.t.Helper()
	a := e.caller("Alpha")
	if err := tenant.Grant(e.ctx, e.store.Pool, a.account, tenant.GrantTask, "task1"); err != nil {
		e.t.Fatal(err)
	}
	return a
}

// wantNothingStarted checks that a refusal left no trace here or upstream.
func (e *env) wantNothingStarted() {
	e.t.Helper()
	if got := e.fake.Requests(); len(got) != 0 {
		e.t.Errorf("upstream got %+v", got)
	}
	for _, table := range []string{"runs", "cache_entries", "cache_events"} {
		if n := e.count("SELECT count(*) FROM " + table); n != 0 {
			e.t.Errorf("%d rows in %s", n, table)
		}
	}
}

func TestUnknownStartOptionsAreRefused(t *testing.T) {
	// The query, and what the message must name.
	everywhere := map[string]string{
		"webhooks=W10":                       "waitForFinish",
		"webhooks=":                          "waitForFinish",
		"webhooks":                           "waitForFinish",
		"web%68ooks=W10":                     "waitForFinish",
		"timeout=60&webhooks=W10":            "waitForFinish",
		"aaa=1&webhooks=W10":                 "waitForFinish",
		"webhooks=W10&maxTotalChargeUsd=bad": "waitForFinish",
		"Webhooks=W10":                       `\"Webhooks\"`,
		"webhooks%5B%5D=W10":                 `\"webhooks[]\"`,
		"webhooks%20=W10":                    `\"webhooks \"`,
		"somethingNew=1":                     `\"somethingNew\"`,
		"Timeout=60":                         `\"Timeout\"`,
		"timeout=60&somethingNew=1&memory=1": `\"somethingNew\"`,
		"=1":                                 `\"\"`,
		"signature=x":                        `\"signature\"`,
	}
	for _, v := range startVariants() {
		t.Run(v.method+v.path(), func(t *testing.T) {
			e := newEnv(t)
			a := e.starter()
			refused := map[string]string{}
			for q, name := range everywhere {
				refused[q] = name
			}
			// Options that only another endpoint has.
			if v.op != "runs" {
				refused["waitForFinish=5"] = `\"waitForFinish\"`
			}
			if v.op != "run-sync" {
				refused["outputRecordKey=OUTPUT"] = `\"outputRecordKey\"`
			}
			if v.op != "run-sync-get-dataset-items" {
				refused["format=json"] = `\"format\"`
			}
			if strings.Contains(v.prefix, "actor-tasks") {
				refused["forcePermissionLevel=LIMITED_PERMISSIONS"] = `\"forcePermissionLevel\"`
			}
			for q, name := range refused {
				r := a.do(v.method, v.path()+"?"+q, "")
				if r.status != 400 || !strings.Contains(r.body, `"type":"start-option-not-allowed"`) || !strings.Contains(r.body, name) || r.cache() != "" {
					t.Errorf("?%s = %d %s %v", q, r.status, r.body, r.header)
				}
			}
			e.wantNothingStarted()
		})
	}
}

func TestDocumentedStartOptionsWork(t *testing.T) {
	// From https://docs.apify.com/api/v2
	start := url.Values{"timeout": {"60"}, "memory": {"512"}, "maxItems": {"3"}, "maxTotalChargeUsd": {"1.5"}, "restartOnError": {"true"}, "build": {"beta"}}
	items := url.Values{}
	for _, k := range []string{"clean", "offset", "limit", "fields", "outputFields", "omit", "unwind", "flatten", "desc", "attachment", "delimiter",
		"bom", "xmlRoot", "xmlRow", "skipHeaderRow", "skipHidden", "skipEmpty", "simplified", "view", "skipFailedPages", "feedTitle", "feedDescription"} {
		items.Set(k, "1")
	}
	items.Set("format", "csv")
	for _, v := range startVariants() {
		t.Run(v.method+v.path(), func(t *testing.T) {
			e := newEnv(t)
			a := e.starter()
			q := url.Values{"token": {a.key}}
			add := func(more url.Values) {
				for k, v := range more {
					q[k] = v
				}
			}
			add(start)
			if !strings.Contains(v.prefix, "actor-tasks") {
				q.Set("forcePermissionLevel", "FULL_PERMISSIONS")
			}
			switch v.op {
			case "runs":
				q.Set("waitForFinish", "5")
			case "run-sync":
				q.Set("outputRecordKey", "INPUT")
			default:
				add(items)
			}
			body := ""
			if v.method == "POST" {
				body = `{"q":1}`
			}
			r := a.want(201, v.method, v.path()+"?"+q.Encode(), body)
			if r.cache() != "MISS" {
				t.Errorf("cache %q", r.cache())
			}
			// Only start options go to the start, with the forced permissions.
			want := url.Values{"forcePermissionLevel": {"LIMITED_PERMISSIONS"}}
			for k, v := range start {
				want[k] = v
			}
			if got := e.upstream(0).Query; got != want.Encode() {
				t.Errorf("the start got %s, want %s", got, want.Encode())
			}
			switch v.op {
			case "run-sync":
				if r.body != body {
					t.Errorf("record %q, want %q", r.body, body)
				}
			case "run-sync-get-dataset-items":
				all := e.fake.Requests()
				i := slices.IndexFunc(all, func(q fakeapify.Request) bool {
					return strings.HasSuffix(q.Path, "/items") && strings.Contains(q.Query, "feedTitle")
				})
				if i < 0 || all[i].Query != items.Encode() {
					t.Errorf("the dataset did not get exactly the output options: %+v", all)
				}
			}
			e.wantRuns(1)
			// A refusal is not answered from the cache either.
			a.want(400, v.method, v.path()+"?"+q.Encode()+"&webhooks=W10", body)
			if r := a.want(201, v.method, v.path()+"?"+q.Encode(), body); r.cache() != "HIT" {
				t.Errorf("cache %q after a refusal", r.cache())
			}
			e.wantRuns(1)
		})
	}
}

// Go reads no query with very many parameters, so none of them can be checked.
func TestStartWithAnUnreadableQuery(t *testing.T) {
	for _, v := range startVariants() {
		t.Run(v.method+v.path(), func(t *testing.T) {
			e := newEnv(t)
			a := e.starter()
			for _, q := range []string{"timeout=%zz", "timeout=1;webhooks=W10", "webhooks=W10" + strings.Repeat("&timeout=1", 10_001)} {
				if r := a.do(v.method, v.path()+"?"+q, ""); r.status != 400 || !strings.Contains(r.body, `"type":"invalid-query"`) {
					t.Errorf("?%.30s = %d %s", q, r.status, r.body)
				}
			}
			e.wantNothingStarted()
		})
	}
}

func TestPermissionLevelIsTheClientsIfAllowed(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.AllowFullPermissionActors = true })
	e.starter().want(201, "POST", runs1+"?forcePermissionLevel=FULL_PERMISSIONS", "{}")
	if q := e.upstream(0).Query; !strings.Contains(q, "forcePermissionLevel=FULL_PERMISSIONS") {
		t.Errorf("the start got %s", q)
	}
}

// GET on runs is the list, which has parameters of its own.
func TestListingRunsStartsNothing(t *testing.T) {
	e := newEnv(t)
	a := e.starter()
	for _, prefix := range []string{"/v2/actors/actPublic1", "/v2/acts/actPublic1", "/v2/actor-tasks/task1"} {
		a.want(200, "GET", prefix+"/runs?limit=5&desc=1&webhooks=W10", "")
	}
	e.wantRuns(0)
	if n := e.count("SELECT count(*) FROM runs"); n != 0 {
		t.Errorf("%d runs recorded", n)
	}
	for _, r := range e.fake.Requests() {
		if r.Method != "GET" || strings.Contains(r.Query, "webhooks") {
			t.Errorf("upstream got %+v", r)
		}
	}
}
