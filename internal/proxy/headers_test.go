package proxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const page = `<!doctype html><p id="state">static</p><script>document.getElementById("state").textContent = "scripted"</script>`

// wantStrict checks that both headers have exactly the proxy's value.
func wantStrict(t *testing.T, h http.Header) {
	t.Helper()
	for name, want := range map[string]string{"Content-Security-Policy": "sandbox", "X-Content-Type-Options": "nosniff"} {
		if got := h.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want only %q", name, got, want)
		}
	}
}

// policies are what upstream may send by itself.
var policies = map[string]http.Header{
	"no policy":  {},
	"one policy": {"Content-Security-Policy": {"default-src *"}, "X-Content-Type-Options": {"none"}},
	"several policies": {"content-security-policy": {"default-src *", "sandbox allow-scripts allow-same-origin"},
		"Content-Security-Policy": {"script-src 'unsafe-inline'"}, "x-content-type-options": {"", "none"}},
}

// servePage makes upstream answer reads of stored data with an HTML page.
func servePage(e *env, status int, policy http.Header) {
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet && r.Method != http.MethodHead || !strings.Contains(r.URL.Path, "/records/") && !strings.HasSuffix(r.URL.Path, "/items") || r.URL.Query().Get("format") == "json" {
				return false // the cache looks at a few items as JSON
			}
			for k, v := range policy {
				w.Header()[k] = v
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="page.html"`)
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Expose-Headers", "X-Apify-Pagination-Total")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, page)
			return true
		}
	})
}

func TestStoredPagesAreStrict(t *testing.T) {
	for name, policy := range policies {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c := e.caller("Example Robotics")
			store := c.want(201, "POST", "/v2/key-value-stores", "").id(t)
			dataset := c.want(201, "POST", "/v2/datasets", "").id(t)
			check := func(what string, r reply, status int, body string) {
				t.Helper()
				if r.status != status || r.body != body {
					t.Errorf("%s: %d %q, want %d %q", what, r.status, r.body, status, body)
				}
				for k, want := range map[string]string{"Content-Type": "text/html; charset=utf-8", "Content-Disposition": `attachment; filename="page.html"`,
					"Access-Control-Allow-Origin": "*", "Access-Control-Expose-Headers": "X-Apify-Pagination-Total"} {
					if got := r.header.Get(k); got != want {
						t.Errorf("%s: %s = %q, want %q", what, k, got, want)
					}
				}
				wantStrict(t, r.header)
			}
			for _, status := range []int{200, 404, 500} {
				servePage(e, status, policy)
				for _, path := range []string{"/v2/key-value-stores/" + store + "/records/page", "/v2/datasets/" + dataset + "/items?format=html"} {
					check("GET "+path, c.do("GET", path, ""), status, page)
					check("HEAD "+path, c.do("HEAD", path, ""), status, "")
				}
			}
			servePage(e, 200, policy)
			for _, op := range []string{"run-sync", "run-sync-get-dataset-items"} {
				path := "/v2/acts/example~scraper/" + op
				for _, cached := range []string{cacheMiss, cacheHit} {
					r := c.do("POST", path, `{"op":"`+op+`"}`)
					check(op, r, 201, page)
					if got := r.header.Get(cacheHeader); got != cached {
						t.Errorf("%s: cache = %q, want %q", op, got, cached)
					}
				}
			}
		})
	}
}

func TestSyncWithoutOutputIsStrict(t *testing.T) {
	e := newEnv(t)
	r := e.caller("Example Robotics").want(201, "POST", "/v2/acts/example~scraper/run-sync", "{}")
	if r.body != "" || r.header.Get("Content-Type") != "" {
		t.Errorf("%q %v", r.body, r.header)
	}
	wantStrict(t, r.header)
}

func TestBufferedResponsesAreStrict(t *testing.T) {
	for name, policy := range policies {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c := e.caller("Example Robotics")
			run := c.want(201, "POST", "/v2/acts/example~scraper/runs", "{}").id(t)
			for _, status := range []int{200, 404, 503} {
				e.fake.Change(func() {
					e.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
						for k, v := range policy {
							w.Header()[k] = v
						}
						w.Header().Set("Content-Type", "text/html")
						w.Header().Set("Access-Control-Allow-Origin", "*")
						w.WriteHeader(status)
						_, _ = io.WriteString(w, page)
						return true
					}
				})
				r := c.want(status, "GET", "/v2/actor-runs/"+run, "")
				if r.body != page || r.header.Get("Content-Type") != "text/html" || r.header.Get("Access-Control-Allow-Origin") != "*" {
					t.Errorf("response changed: %q %v", r.body, r.header)
				}
				wantStrict(t, r.header)
			}
			// The Actor lookup fails, and the error of upstream is passed on.
			r := c.want(503, "GET", "/v2/acts/example~crawler", "")
			if r.body != page {
				t.Errorf("body = %q", r.body)
			}
			wantStrict(t, r.header)
		})
	}
}

func TestGeneratedResponsesAreStrict(t *testing.T) {
	e := newEnv(t)
	c := e.caller("Example Robotics")
	run := c.want(201, "POST", "/v2/acts/example~scraper/runs", "{}").id(t)
	for _, v := range []struct {
		status             int
		method, path, body string
		header             []string
	}{
		{204, "OPTIONS", "/v2/acts", "", nil},
		{401, "GET", "/v2/acts", "", []string{"Authorization", "Bearer wrong"}},
		{400, "GET", "/v2/acts?method=DELETE", "", nil},
		{403, "GET", "/v2/webhooks", "", nil},
		{403, "PATCH", "/v2/%3Cscript%3E", "", nil},
		{404, "GET", "/v2/actor-runs/missing", "", nil},
		{403, "HEAD", "/v2/actor-runs/missing/log", "", nil},
		{400, "GET", "/v2/actor-runs?limit=x", "", nil},
		{413, "POST", "/v2/acts/example~scraper/runs", strings.Repeat("x", 1<<20+1), nil},
		{409, "DELETE", "/v2/actor-runs/" + run, "", nil},
		{200, "GET", "/v2/users/me", "", nil},
		{200, "GET", "/v2/actor-runs", "", nil},
		{200, "GET", "/v2/datasets", "", nil},
	} {
		r := c.want(v.status, v.method, v.path, v.body, v.header...)
		if r.header.Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s %s: CORS changed: %v", v.method, v.path, r.header)
		}
		wantStrict(t, r.header)
	}

	e.fake.Close()
	wantStrict(t, c.want(502, "GET", "/v2/store", "").header)
	e.store.Pool.Close()
	wantStrict(t, c.want(503, "GET", "/v2/store", "").header)
}

func TestAnswerForACallerWhoLeftIsStrict(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(e.ctx)
	cancel()
	r := httptest.NewRequest("GET", "/v2/store", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+e.caller("Example Robotics").key)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != statusClientClosed {
		t.Errorf("status = %d", w.Code)
	}
	wantStrict(t, w.Result().Header)
}

// An informational response passes its headers on and clears them, so the final
// one must not rely on what was set before.
func TestResponsesAfterEarlyHintsAreStrict(t *testing.T) {
	e := newEnv(t)
	c := e.caller("Example Robotics")
	for _, lost := range []bool{false, true} {
		e.fake.Change(func() {
			e.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Security-Policy", "default-src *")
				w.WriteHeader(http.StatusEarlyHints)
				if lost {
					panic(http.ErrAbortHandler)
				}
				_, _ = io.WriteString(w, page)
				return true
			}
		})
		status := 200
		if lost {
			status = 502
		}
		wantStrict(t, c.want(status, "GET", "/v2/store", "").header)
	}
}

func TestStrictResponsesStillStream(t *testing.T) {
	e := newEnv(t)
	c := e.caller("Example Robotics")
	run := c.want(201, "POST", "/v2/acts/example~scraper/runs", "{}").id(t)
	next := make(chan struct{})
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			_, _ = io.WriteString(w, "one\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-next:
			case <-time.After(10 * time.Second):
			}
			_, _ = io.WriteString(w, "two\n")
			return true
		}
	})
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v2/actor-runs/"+run+"/log", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp == nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	wantStrict(t, resp.Header)
	lines := bufio.NewReader(resp.Body)
	if line, err := lines.ReadString('\n'); line != "one\n" {
		t.Fatalf("%q %v", line, err)
	}
	close(next)
	if line, err := lines.ReadString('\n'); line != "two\n" {
		t.Fatalf("%q %v", line, err)
	}
}

// TestBrowserDoesNotRunStoredPages opens pages in the Chromium or Chrome that
// TEST_BROWSER names.
func TestBrowserDoesNotRunStoredPages(t *testing.T) {
	browser := os.Getenv("TEST_BROWSER")
	if browser == "" {
		t.Skip("TEST_BROWSER is not set")
	}
	e := newEnv(t)
	c := e.caller("Example Robotics")
	id := c.want(201, "POST", "/v2/key-value-stores", "").id(t)
	html := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-same-origin")
		_, _ = io.WriteString(w, page)
	}
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, "/records/") {
				return false
			}
			html(w)
			return true
		}
	})
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { html(w) }))
	t.Cleanup(direct.Close)
	open := func(url string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(e.ctx, time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, browser, "--headless", "--no-sandbox", "--disable-gpu", "--user-data-dir="+t.TempDir(), "--dump-dom", url).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if dom := open(direct.URL); !strings.Contains(dom, ">scripted</p>") {
		t.Fatalf("the browser does not run scripts at all: %s", dom)
	}
	if dom := open(e.srv.URL + "/v2/key-value-stores/" + id + "/records/page?token=" + c.key); !strings.Contains(dom, ">static</p>") {
		t.Errorf("the page was not shown, or its script ran: %s", dom)
	}
}
