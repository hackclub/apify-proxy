// Package auth reads the caller's API key from a request.
package auth

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

var (
	// ErrNoCredential reports a request without an API key.
	ErrNoCredential = errors.New("no API key")
	// ErrMethodOverride reports the upstream API's ?method= parameter. It
	// would turn an allowed GET into a write after the policy check.
	ErrMethodOverride = errors.New("the method query parameter is not supported")
	// ErrBadQuery reports a query that upstream might read differently.
	ErrBadQuery = errors.New("malformed query string")
)

// Credential returns the API key and the query string without it. Other
// parameters keep their exact order and encoding.
func Credential(r *http.Request) (key, query string, err error) {
	var kept []string
	var fromQuery string
	for part := range strings.SplitSeq(r.URL.RawQuery, "&") {
		if part == "" {
			continue
		}
		rawName, rawValue, _ := strings.Cut(part, "=")
		name, err1 := url.QueryUnescape(rawName)
		value, err2 := url.QueryUnescape(rawValue)
		if err1 != nil || err2 != nil || strings.Contains(part, ";") {
			return "", "", ErrBadQuery
		}
		switch strings.ToLower(name) {
		case "token":
			if fromQuery == "" {
				fromQuery = value
			}
		case "method":
			return "", "", ErrMethodOverride
		default:
			kept = append(kept, part)
		}
	}
	query = strings.Join(kept, "&")
	if scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "bearer") {
		key = strings.TrimSpace(value)
	} else if r.Header.Get("Authorization") == "" {
		key = fromQuery
	}
	if key == "" {
		return "", query, ErrNoCredential
	}
	return key, query, nil
}
