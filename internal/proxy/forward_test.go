package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/apify"
)

const upstreamToken = "upstream-token-example"

// forwardServer exposes only the forwarder: every request goes upstream.
func forwardServer(t *testing.T, upstream http.HandlerFunc) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	client, err := apify.New(up.URL, upstreamToken, "")
	if err != nil {
		t.Fatal(err)
	}
	f := newForwarder(client, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.forward(w, r, r.URL.EscapedPath(), r.URL.RawQuery)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func noRedirect() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func TestForwardIsTransparent(t *testing.T) {
	blob := make([]byte, 1<<20)
	_, _ = rand.Read(blob)
	for _, method := range []string{"GET", "POST", "PUT", "DELETE", "HEAD"} {
		t.Run(method, func(t *testing.T) {
			var gotBody []byte
			var got *http.Request
			srv := forwardServer(t, func(w http.ResponseWriter, r *http.Request) {
				got, gotBody = r, nil
				gotBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("X-Apify-Pagination-Total", "7")
				w.Header().Set("X-RateLimit-Limit", "60")
				w.Header().Add("Set-Cookie", "session=upstream")
				w.WriteHeader(http.StatusTeapot)
				_, _ = w.Write(blob)
			})
			var body io.Reader
			if method == "POST" || method == "PUT" {
				body = bytes.NewReader(blob)
			}
			req, _ := http.NewRequest(method, srv.URL+"/v2/key-value-stores/s/records/a%20b!?b=2&a=%2F&a=1", body)
			req.Header.Set("Authorization", "Bearer caller-key")
			req.Header.Set("Cookie", "secret=1")
			req.Header.Set("X-HTTP-Method-Override", "DELETE")
			req.Header.Set("User-Agent", "example-client/1")
			req.Header.Set("X-Custom", "kept")
			resp, err := noRedirect().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			out, _ := io.ReadAll(resp.Body)
			if got.Method != method || got.URL.EscapedPath() != "/v2/key-value-stores/s/records/a%20b%21" && got.URL.EscapedPath() != "/v2/key-value-stores/s/records/a%20b!" {
				t.Errorf("upstream saw %s %s", got.Method, got.URL.EscapedPath())
			}
			if got.URL.RawQuery != "b=2&a=%2F&a=1" {
				t.Errorf("query = %q", got.URL.RawQuery)
			}
			if got.Header.Get("Authorization") != "Bearer "+upstreamToken {
				t.Error("upstream token missing")
			}
			for _, h := range []string{"Cookie", "X-Http-Method-Override", "X-Forwarded-For"} {
				if got.Header.Get(h) != "" {
					t.Errorf("%s was forwarded", h)
				}
			}
			if got.Header.Get("User-Agent") != "example-client/1" || got.Header.Get("X-Custom") != "kept" {
				t.Error("client headers changed")
			}
			if body != nil && !bytes.Equal(gotBody, blob) {
				t.Error("request body changed")
			}
			if resp.StatusCode != http.StatusTeapot || resp.Header.Get("Content-Type") != "application/x-ndjson" ||
				resp.Header.Get("Content-Encoding") != "gzip" || resp.Header.Get("X-Apify-Pagination-Total") != "7" || resp.Header.Get("X-RateLimit-Limit") != "60" {
				t.Errorf("response changed: %d %v", resp.StatusCode, resp.Header)
			}
			if resp.Header.Get("Set-Cookie") != "" {
				t.Error("upstream cookie reached the client")
			}
			if method != "HEAD" && !bytes.Equal(out, blob) {
				t.Error("response body changed")
			}
		})
	}
}

func TestForwardStreamsWithoutBuffering(t *testing.T) {
	next := make(chan struct{})
	srv := forwardServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{\"n\":1}\n")
		_ = http.NewResponseController(w).Flush()
		<-next
		_, _ = io.WriteString(w, "{\"n\":2}\n")
	})
	resp, err := http.Get(srv.URL + "/v2/logs/r")
	if err != nil || resp == nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewReader(resp.Body)
	if line, err := lines.ReadString('\n'); err != nil || line != "{\"n\":1}\n" {
		t.Fatalf("%q %v", line, err)
	}
	close(next)
	if line, _ := lines.ReadString('\n'); line != "{\"n\":2}\n" {
		t.Fatalf("%q", line)
	}
}

func TestForwardCancelsUpstreamWhenTheClientLeaves(t *testing.T) {
	gone := make(chan struct{})
	started := make(chan struct{})
	srv := forwardServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_ = http.NewResponseController(w).Flush()
		close(started)
		<-r.Context().Done()
		close(gone)
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v2/logs/r", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	<-started
	cancel()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request kept running")
	}
}

func TestForwardTruncationIsVisibleToTheClient(t *testing.T) {
	srv := forwardServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, "partial")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	resp, err := http.Get(srv.URL + "/v2/datasets/d/items")
	if err != nil || resp == nil {
		return
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("a truncated response looked complete")
	}
}

func TestForwardUpstreamDown(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	up.Close()
	client, _ := apify.New(up.URL, upstreamToken, "")
	f := newForwarder(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	f.forward(w, httptest.NewRequest("GET", "/v2/store", nil), "/v2/store", "")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"type":"upstream-unavailable"`) || strings.Contains(w.Body.String(), "127.0.0.1") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestForwardDoesNotFollowRedirects(t *testing.T) {
	srv := forwardServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://storage.example.com/signed", http.StatusFound)
	})
	resp, err := noRedirect().Get(srv.URL + "/v2/key-value-stores/s/records/k")
	if err != nil || resp == nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "https://storage.example.com/signed" {
		t.Errorf("%d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}
