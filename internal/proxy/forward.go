package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"

	"github.com/hackclub/apify-proxy/internal/apify"
)

// forwarder streams a request to Apify and the response back, unchanged
// except for credentials, cookies and hop-by-hop headers.
type forwarder struct {
	client *apify.Client
	log    *slog.Logger
}

func newForwarder(c *apify.Client, log *slog.Logger) *forwarder {
	return &forwarder{client: c, log: log}
}

// dropHeaders are request headers that must not reach Apify: the caller's
// cookies, method overrides, and protocol upgrades.
var dropHeaders = []string{"Cookie", "X-Http-Method-Override", "X-Http-Method", "X-Method-Override", "Upgrade"}

func cleanHeader(h http.Header) http.Header {
	out := h.Clone()
	for _, name := range dropHeaders {
		out.Del(name)
	}
	return out
}

// forward sends the request to an already authorized upstream path.
func (f *forwarder) forward(w http.ResponseWriter, r *http.Request, escapedPath, rawQuery string) {
	f.forwardAs(w, r, escapedPath, rawQuery, nil, nil)
}

// forwardAs also translates upstream statuses, and drops the body of the
// upstream statuses in empty.
func (f *forwarder) forwardAs(w http.ResponseWriter, r *http.Request, escapedPath, rawQuery string, statuses map[int]int, empty []int) {
	target, err := f.client.URL(escapedPath, rawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid-path", "The request path is malformed.")
		return
	}
	in := r.Clone(r.Context())
	in.Header = cleanHeader(r.Header)
	rp := &httputil.ReverseProxy{
		Transport:     f.client.Transport,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(f.log.Handler(), slog.LevelWarn),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = target
			pr.Out.Host = target.Host
			f.client.Authorize(pr.Out.Header)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if slices.Contains(empty, resp.StatusCode) {
				_ = resp.Body.Close()
				resp.Body, resp.ContentLength = http.NoBody, 0
				resp.Header.Del("Content-Type")
				resp.Header.Del("Content-Encoding")
				resp.Header.Set("Content-Length", "0")
			}
			if to, ok := statuses[resp.StatusCode]; ok {
				resp.StatusCode = to
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeUpstreamError(w, r.Context(), f.log, err)
		},
	}
	rp.ServeHTTP(w, in)
}

// statusClientClosed is logged when the caller left before an answer existed.
const statusClientClosed = 499

func writeUpstreamError(w http.ResponseWriter, ctx context.Context, log *slog.Logger, err error) {
	if ctx.Err() != nil {
		w.WriteHeader(statusClientClosed)
		return
	}
	if tooBig, ok := errors.AsType[*http.MaxBytesError](err); ok {
		_ = tooBig
		writeError(w, http.StatusRequestEntityTooLarge, "request-too-large", "The request body is too large.")
		return
	}
	log.Warn("upstream request failed", "err", err)
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		writeError(w, http.StatusGatewayTimeout, "upstream-timeout", "Apify did not answer in time.")
		return
	}
	writeError(w, http.StatusBadGateway, "upstream-unavailable", "Apify could not be reached.")
}

// writeError answers in the shape of Apify's own errors.
func writeError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"type": kind, "message": message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
