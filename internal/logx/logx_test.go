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

func TestRequestLogOmitsTheQuery(t *testing.T) {
	var buf bytes.Buffer
	h := Requests(New(&buf, slog.LevelInfo), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusTeapot)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v2/datasets/abc?token=supersecret&webhooks=zzz", nil))
	out := buf.String()
	if strings.Contains(out, "supersecret") || strings.Contains(out, "webhooks") {
		t.Errorf("query logged: %s", out)
	}
	if !strings.Contains(out, `"status":418`) || !strings.Contains(out, "/v2/datasets/abc") {
		t.Errorf("missing fields: %s", out)
	}
}
