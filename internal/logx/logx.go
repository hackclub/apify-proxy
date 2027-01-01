// Package logx provides structured logs that never contain credentials.
package logx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var secretPatterns = regexp.MustCompile(`apxc?_[A-Za-z0-9_-]+|apify_(?:api|proxy)_[A-Za-z0-9]+|(?i:bearer) +[^\s"']+|(?i:basic) +[A-Za-z0-9+/=]{8,}`)

// New returns a JSON logger. It removes the given secret values, anything
// shaped like a credential, and URL query strings inside errors.
func New(w io.Writer, level slog.Leveler, secrets ...string) *slog.Logger {
	var pairs []string
	for _, s := range secrets {
		if s != "" {
			pairs = append(pairs, s, "[redacted]")
		}
	}
	known := strings.NewReplacer(pairs...)
	clean := func(s string) string {
		return secretPatterns.ReplaceAllString(known.Replace(s), "[redacted]")
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			// Only these kinds can hold text.
			//exhaustive:ignore
			switch a.Value.Kind() {
			case slog.KindString:
				a.Value = slog.StringValue(clean(a.Value.String()))
			case slog.KindAny:
				switch v := a.Value.Any().(type) {
				case error:
					a.Value = slog.StringValue(clean(Err(v)))
				case *slog.Source, nil:
				default:
					a.Value = slog.StringValue(clean(fmt.Sprint(v)))
				}
			default:
			}
			return a
		},
	}))
}

// Err describes an error without the query string of any URL in it.
func Err(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if ue, ok := errors.AsType[*url.Error](err); ok {
		if before, _, found := strings.Cut(ue.URL, "?"); found {
			msg = strings.ReplaceAll(msg, ue.URL, before)
		}
	}
	return msg
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *recorder) WriteHeader(code int) {
	// 1xx responses are informational; the final status comes later.
	if r.status == 0 && code >= 200 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach Flush.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

type accountKey struct{}

// SetAccount adds the caller's account to the request log line.
func SetAccount(ctx context.Context, id string) {
	if p, ok := ctx.Value(accountKey{}).(*string); ok {
		*p = id
	}
}

// Requests logs one line per request: path only, never the query or body.
func Requests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		var account string
		rec := &recorder{ResponseWriter: w}
		path, method := r.URL.Path, r.Method
		defer func() {
			log.Info("request", "method", method, "path", path, "status", rec.status,
				"bytes", rec.bytes, "ms", time.Since(start).Milliseconds(), "account", account)
		}()
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), accountKey{}, &account)))
	})
}
