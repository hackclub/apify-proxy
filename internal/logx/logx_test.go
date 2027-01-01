package logx

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLoggerRedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelDebug, "upstream-secret-value", "")
	urlErr := &url.Error{Op: "Get", URL: "https://api.example.com/v2/x?token=abc123&input=private", Err: errors.New("boom")}
	log.With("outer", "upstream-secret-value").Error("failed for upstream-secret-value",
		"err", fmt.Errorf("wrapped: %w", urlErr),
		"key", "apx_abcdefghijklmnop", "claim", "apxc_qrstuvwxyz", "header", "Bearer zzzzzzzz",
		slog.Group("g", "inner", "apify_api_Example123"))
	out := buf.String()
	for _, bad := range []string{"upstream-secret-value", "abc123", "private", "apx_abcdefghijklmnop", "qrstuvwxyz", "zzzzzzzz", "apify_api_Example123"} {
		if strings.Contains(out, bad) {
			t.Errorf("log contains %q: %s", bad, out)
		}
	}
	if !strings.Contains(out, "boom") {
		t.Errorf("the cause was lost: %s", out)
	}
}

func TestRequestLogOmitsThePathAndTheQuery(t *testing.T) {
	var buf bytes.Buffer
	mux := http.NewServeMux()
	teapot := func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusTeapot) }
	mux.HandleFunc("GET /v2/datasets/{storage}", teapot)
	mux.HandleFunc("/any/{id}", teapot)
	h := Requests(New(&buf, slog.LevelInfo), mux)
	for _, c := range []struct{ method, target, want string }{
		{"GET", "/v2/datasets/supersecret?token=supersecret&webhooks=zzz", `"method":"GET","route":"/v2/datasets/{storage}","status":418`},
		{"POST", "/any/supersecret", `"method":"POST","route":"/any/{id}","status":418`},
		{"GET", "/supersecret", `"method":"GET","route":"unmatched","status":404`},
		{"PUT", "/v2/datasets/supersecret", `"method":"PUT","route":"unmatched","status":405`},
	} {
		buf.Reset()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.target, nil))
		out := buf.String()
		if strings.Contains(out, "supersecret") || strings.Contains(out, "webhooks") {
			t.Errorf("path or query logged: %s", out)
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("%s, want %s", out, c.want)
		}
	}
}

// The line is also written when a handler panics, which ends a response early.
func TestRequestLogAfterAPanic(t *testing.T) {
	var buf bytes.Buffer
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/datasets/{storage}", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	func() {
		defer func() { _ = recover() }()
		Requests(New(&buf, slog.LevelInfo), mux).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v2/datasets/supersecret", nil))
	}()
	if out := buf.String(); strings.Contains(out, "supersecret") || !strings.Contains(out, `"route":"/v2/datasets/{storage}"`) {
		t.Errorf("%s", out)
	}
}

func TestErrorsNameNoStorage(t *testing.T) {
	get := func(u string) error { return &url.Error{Op: "Get", URL: u, Err: errors.New("boom")} }
	for name, err := range map[string]error{
		"whole URL": get("https://api.example.com/v2/datasets/supersecret/items?token=supersecret"),
		"path only": get("/v2/key-value-stores/supersecret/records/supersecret"),
		"name":      get("https://api.example.com/v2/request-queues/shared~supersecret"),
		"joined":    errors.Join(get("/v2/actors/a"), fmt.Errorf("wrapped: %w", get("/v2/datasets/supersecret?x=supersecret")), get("/v2/datasets/supersecret")),
		"flattened": errors.New(get("/v2/datasets/supersecret").Error()),
	} {
		out := Err(err)
		if strings.Contains(out, "supersecret") || !strings.Contains(out, "boom") || !strings.Contains(out, "/v2/") {
			t.Errorf("%s: %s", name, out)
		}
	}
	// Other URLs stay, without their query.
	if got := Err(get("https://api.example.com/v2/actor-runs/run1?x=1")); got != `Get "https://api.example.com/v2/actor-runs/run1": boom` {
		t.Error(got)
	}
}
