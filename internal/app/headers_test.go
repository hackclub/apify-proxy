package app

import (
	"net/http"
	"strings"
	"testing"
)

func TestOnlyTheAPIIsSandboxed(t *testing.T) {
	e := newEnv(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequest("GET", e.srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("operator", password)
		resp, err := client.Do(req)
		if err != nil || resp == nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	// The router itself answers the paths that are not clean.
	for path, redirect := range map[string]bool{"/v2": true, "/v2//acts": true, "//v2/acts": true, "/v2/x/../acts": true, "/v2/": false, "/v2/acts": false} {
		r := get(path)
		if got := r.StatusCode/100 == 3; got != redirect {
			t.Errorf("%s = %d", path, r.StatusCode)
		}
		csp, sniff := r.Header.Values("Content-Security-Policy"), r.Header.Values("X-Content-Type-Options")
		if len(csp) != 1 || csp[0] != "sandbox" || len(sniff) != 1 || sniff[0] != "nosniff" {
			t.Errorf("%s: %q %q", path, csp, sniff)
		}
	}
	for path, want := range map[string]string{
		"/admin/": "script-src 'self'", "/admin/api/overview": "script-src 'self'", "/approve/": "script-src 'self'", "/approve/assets/app.js": "script-src 'self'",
		"/oauth/hcb/callback": "default-src 'none'", "/mcp": "", "/health": "", "/healthz": "", "/": "", "/v20": "", "/v2x/acts": "",
	} {
		csp := strings.Join(get(path).Header.Values("Content-Security-Policy"), ", ")
		if strings.Contains(csp, "sandbox") || !strings.Contains(csp, want) || want == "" && csp != "" {
			t.Errorf("%s: policy = %q", path, csp)
		}
	}
}
