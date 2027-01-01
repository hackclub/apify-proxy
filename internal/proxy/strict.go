package proxy

import (
	"net/http"
	"path"
	"strings"
)

// strictWriter makes a response safe to open in a browser, because anybody can
// store a page that is then served from this origin. It sets its headers last,
// when the response is sent, so that no header of upstream replaces them.
type strictWriter struct {
	http.ResponseWriter
	sent bool
}

func (w *strictWriter) WriteHeader(status int) {
	h := w.Header()
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	// An informational response comes before the real one.
	w.sent = w.sent || status >= 200
	w.ResponseWriter.WriteHeader(status)
}

func (w *strictWriter) Write(b []byte) (int, error) {
	if !w.sent {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush.
func (w *strictWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Strict sets the headers of the API on everything that next answers below
// /v2. A router answers some of these paths itself, such as /v2//acts.
func Strict(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := path.Clean(r.URL.Path); p == "/v2" || strings.HasPrefix(p, "/v2/") {
			w = &strictWriter{ResponseWriter: w}
		}
		next.ServeHTTP(w, r)
	})
}
