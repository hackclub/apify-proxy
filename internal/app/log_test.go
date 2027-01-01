package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/apify"
)

// requests returns the routes of the logged requests, with their methods.
func (e *env) requests() []string {
	e.t.Helper()
	out := []string{}
	for line := range strings.Lines(e.logs.String()) {
		var v struct{ Msg, Method, Route string }
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			e.t.Fatalf("%s: %v", line, err)
		}
		if v.Msg == "request" {
			out = append(out, v.Method+" "+v.Route)
		}
	}
	return out
}

func TestRequestLogHasTheRoute(t *testing.T) {
	e := newEnv(t)
	account, key := e.account("Alpha", "child-one")
	operator := func(r *http.Request) { r.SetBasicAuth("operator", password) }
	caller := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
	stranger := func(*http.Request) {}
	// "s3cret" stands for storage IDs, names and record keys.
	for _, c := range []struct {
		method, path, want string
		who                func(*http.Request)
	}{
		{"GET", "/v2/datasets/s3cret", "/v2/datasets/{storage}", caller},
		{"GET", "/v2/datasets/s3cret/items?token=s3cret", "/v2/datasets/{storage}/items", caller},
		{"PUT", "/v2/key-value-stores/s3cret/records/s3cret", "/v2/key-value-stores/{storage}/records/{key}", caller},
		{"GET", "/v2/key-value-stores/s%33cret/records/%73%33cret%20x", "/v2/key-value-stores/{storage}/records/{key}", caller},
		{"HEAD", "/v2/key-value-stores/s3cret/records/s3cret", "/v2/key-value-stores/{storage}/records/{key}", caller},
		{"DELETE", "/v2/request-queues/s3cret/requests/s3cret", "/v2/request-queues/{storage}/requests/{request}", caller},
		{"GET", "/v2/actor-runs/s3cret/key-value-store/records/s3cret", "/v2/actor-runs/{run}/key-value-store/records/{key}", caller},
		{"GET", "/v2/acts/s3cret/runs/last/key-value-store/records/s3cret", "/v2/actors/{actor}/runs/last/key-value-store/records/{key}", caller},
		{"GET", "/v2/users/me", "/v2/users/me", caller},
		// The route does not depend on the key.
		{"GET", "/v2/datasets/s3cret/items", "/v2/datasets/{storage}/items", stranger},
		// Denied, malformed and unknown.
		{"PATCH", "/v2/datasets/s3cret", "/v2/", caller},
		{"OPTIONS", "/v2/datasets/s3cret", "/v2/", stranger},
		{"GET", "/v2/datasets/s3cret/s3cret", "/v2/", caller},
		{"GET", "/v2/key-value-stores/x/records/s3cret%2Fs3cret", "/v2/", caller},
		{"GET", "/v2/datasets/s3cret/", "/v2/", caller},
		{"GET", "/v2//datasets/s3cret", "/v2/", caller},
		{"GET", "/v2/x/../datasets/s3cret", "/v2/", caller},
		{"GET", "/datasets/s3cret", "unmatched", stranger},
		{"GET", "/s3cret", "unmatched", stranger},
		{"POST", "/health", "unmatched", stranger},
		{"GET", "/health", "/health", stranger},
		{"GET", "/", "/{$}", stranger},
		// The routers below the first one.
		{"GET", "/admin/api/accounts/" + account, "/admin/api/accounts/{id}", operator},
		{"DELETE", "/admin/api/accounts/" + account + "/grants/dataset/s3cret", "/admin/api/accounts/{id}/grants/{kind}/{resource}", operator},
		{"GET", "/admin/api/s3cret", "/admin/api/", operator},
		{"GET", "/admin/s3cret", "/admin/", operator},
		{"GET", "/admin/api/accounts/s3cret", "/admin/", stranger},
		{"GET", "/approve/s3cret", "/approve/{id}", stranger},
		{"POST", "/mcp", "/mcp", stranger},
	} {
		before := len(e.requests())
		r := e.noRedirect(c.method, c.path, c.who)
		// The line is written after the answer.
		e.eventually("the log line", func() bool { return len(e.requests()) > before })
		if got := e.requests()[before]; got != c.method+" "+c.want {
			t.Errorf("%s %s (%d) is logged as %q, want %q", c.method, c.path, r, got, c.want)
		}
	}
	for _, bad := range []string{"s3cret", `"path"`} {
		if strings.Contains(e.logs.String(), bad) {
			t.Errorf("%s is in the logs:\n%s", bad, e.logs)
		}
	}
}

// Behind a reverse proxy the API works on a copy of the request.
func TestRequestLogHasTheRouteBehindAProxy(t *testing.T) {
	for name, vars := range map[string][]string{
		"no proxy":         nil,
		"trusted proxy":    {"CLIENT_IP_HEADER", "X-Forwarded-For", "TRUSTED_PROXIES", "127.0.0.1,::1"},
		"untrusted proxy":  {"CLIENT_IP_HEADER", "X-Forwarded-For", "TRUSTED_PROXIES", "192.0.2.0/24"},
		"header not there": {"CLIENT_IP_HEADER", "X-Client-Example", "TRUSTED_PROXIES", "127.0.0.1,::1"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, vars...)
			account, key := e.account("Alpha", "child-one")
			for _, c := range []struct {
				method, path, want string
				edit               func(*http.Request)
			}{
				{"GET", "/v2/datasets/s3cret", "/v2/datasets/{storage}", nil},
				{"PUT", "/v2/key-value-stores/s3cret/records/s3cret", "/v2/key-value-stores/{storage}/records/{key}", nil},
				{"GET", "/v2/acts/s3cret/runs/last/dataset/items", "/v2/actors/{actor}/runs/last/dataset/items", nil},
				{"GET", "/v2/users/me", "/v2/users/me", nil},
				{"GET", "/v2/datasets/s3cret", "/v2/datasets/{storage}", func(r *http.Request) { r.Header.Del("Authorization") }},
				{"GET", "/v2/datasets/s3cret/s3cret", "/v2/", nil},
				{"PATCH", "/v2/datasets/s3cret", "/v2/", nil},
				{"OPTIONS", "/v2/datasets/s3cret", "/v2/", nil},
				{"GET", "/s3cret", "unmatched", nil},
				{"GET", "/approve/s3cret", "/approve/{id}", nil},
				{"DELETE", "/admin/api/accounts/" + account + "/grants/dataset/s3cret", "/admin/api/accounts/{id}/grants/{kind}/{resource}",
					func(r *http.Request) { r.SetBasicAuth("operator", password) }},
				{"GET", "/admin/s3cret", "/admin/", func(r *http.Request) { r.SetBasicAuth("operator", password) }},
			} {
				before := len(e.requests())
				status := e.noRedirect(c.method, c.path, func(r *http.Request) {
					r.Header.Set("Authorization", "Bearer "+key)
					r.Header.Set("X-Forwarded-For", "198.51.100.7")
					if c.edit != nil {
						c.edit(r)
					}
				})
				e.eventually("the log line", func() bool { return len(e.requests()) > before })
				if got := e.requests()[before]; got != c.method+" "+c.want {
					t.Errorf("%s %s (%d) is logged as %q, want %q", c.method, c.path, status, got, c.want)
				}
			}
			if strings.Contains(e.logs.String(), "s3cret") {
				t.Errorf("a path is in the logs:\n%s", e.logs)
			}
		})
	}
}

func (e *env) noRedirect(method, path string, edit func(*http.Request)) int {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	edit(req)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil || resp == nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestFailedAdminRequestLogsTheRoute(t *testing.T) {
	e := newEnv(t)
	account, _ := e.account("Alpha", "child-one")
	if _, err := e.store.Pool.Exec(t.Context(), "ALTER TABLE resource_grants RENAME TO gone"); err != nil {
		t.Fatal(err)
	}
	e.admin(500, "DELETE", "/accounts/"+account+"/grants/dataset/s3cret", "")
	if s := e.logs.String(); strings.Contains(s, "s3cret") || !strings.Contains(s, `"msg":"admin request failed","route":"/admin/api/accounts/{id}/grants/{kind}/{resource}"`) {
		t.Errorf("%s", s)
	}
}

// Errors of requests to Apify name their URL, which has the storage ID.
func TestUpstreamErrorsLogNoStorageID(t *testing.T) {
	e := newEnv(t)
	_, key := e.account("Alpha", "child-one")
	id := str(e.data(e.proxy(key, "POST", "/v2/key-value-stores", ""))["id"])
	if id == "" {
		t.Fatal("no store")
	}
	e.apify.Change(func() {
		e.apify.Intercept = func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }
	})
	for _, c := range [][2]string{
		{"GET", "/v2/key-value-stores/" + id}, {"PUT", "/v2/key-value-stores/" + id}, {"DELETE", "/v2/key-value-stores/" + id}, {"GET", "/v2/key-value-stores/" + id + "/keys"},
		{"PUT", "/v2/key-value-stores/" + id + "/records/s3cret"}, {"GET", "/v2/key-value-stores/" + id + "/records/s3cret"},
	} {
		if r := e.proxy(key, c[0], c[1], "{}"); r.status != http.StatusBadGateway {
			t.Errorf("%s %s = %d %s", c[0], c[1], r.status, r.body)
		}
	}
	// The name of a new storage is looked up first.
	if r := e.proxy(key, "POST", "/v2/datasets?name=s3cret", ""); r.status != http.StatusConflict {
		t.Errorf("%d %s", r.status, r.body)
	}
	s := e.logs.String()
	if strings.Contains(s, id) || strings.Contains(s, "s3cret") {
		t.Errorf("a storage ID or key is in the logs:\n%s", s)
	}
	if !strings.Contains(s, "upstream request failed") || !strings.Contains(s, "EOF") {
		t.Errorf("the cause was lost:\n%s", s)
	}
}

func (e *env) data(r reply) (v map[string]any) {
	e.t.Helper()
	if err := apify.DecodeData([]byte(r.body), &v); err != nil {
		e.t.Fatalf("%s: %v", r.body, err)
	}
	return v
}
