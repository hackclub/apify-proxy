// Package cache finds finished or running runs that answer a new request.
package cache

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/andybalholm/brotli"

	"github.com/hackclub/apify-proxy/internal/apify"
)

// ItemParams are the query parameters that shape dataset items.
var ItemParams = []string{"format", "clean", "offset", "limit", "fields", "outputFields",
	"omit", "unwind", "flatten", "desc", "attachment", "delimiter", "bom", "xmlRoot", "xmlRow", "skipHeaderRow", "skipHidden",
	"skipEmpty", "simplified", "view", "skipFailedPages", "feedTitle", "feedDescription"}

// outputParams shape the answer but not the run.
var outputParams = append([]string{"waitForFinish", "outputRecordKey"}, ItemParams...)

// Key returns the SHA-256 that identifies equal starts. It reports false when
// the request cannot be compared safely. Unknown query parameters count as
// part of the start.
func Key(target string, query url.Values, header http.Header, body []byte, maxDecoded int64) ([]byte, bool) {
	input, ok := canonicalInput(header, body, maxDecoded)
	if !ok {
		return nil, false
	}
	options := url.Values{}
	for k, v := range query {
		if !slices.Contains(outputParams, k) {
			options[k] = v
		}
	}
	h := sha256.New()
	// Hashes and encoded values contain no zero byte, so parts cannot run
	// into each other.
	for _, part := range []string{"v1", url.QueryEscape(target), options.Encode()} {
		_, _ = io.WriteString(h, part+"\x00")
	}
	_, _ = h.Write(input)
	return h.Sum(nil), true
}

// canonicalInput hashes the input so that equal JSON documents agree.
func canonicalInput(header http.Header, body []byte, limit int64) ([]byte, bool) {
	var r io.Reader = bytes.NewReader(body)
	switch strings.ToLower(strings.TrimSpace(header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, false
		}
		defer func() { _ = zr.Close() }()
		r = zr
	case "br":
		r = brotli.NewReader(r)
	default:
		return nil, false
	}
	plain, err := apify.ReadAll(r, limit)
	if err != nil {
		return nil, false
	}
	kind := "raw"
	contentType := header.Get("Content-Type")
	media, _, err := mime.ParseMediaType(contentType)
	if contentType == "" || (err == nil && media == "application/json") {
		// A decoder replaces invalid UTF-8, which would make different inputs
		// equal.
		if doc, ok := canonicalJSON(plain); ok && utf8.Valid(plain) {
			plain, kind = doc, "json"
		}
	} else {
		kind = "raw " + contentType
	}
	sum := sha256.New()
	_, _ = io.WriteString(sum, kind+"\x00")
	_, _ = sum.Write(plain)
	return sum.Sum(nil), true
}

// canonicalJSON sorts object keys and removes spacing. Numbers keep their
// exact text.
func canonicalJSON(b []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	out, err := json.Marshal(v)
	return out, err == nil
}

// useful reports whether dataset items are worth sharing: there is at least
// one that is neither empty nor an error report.
func useful(body []byte) bool {
	var items []any
	if err := json.Unmarshal(body, &items); err != nil {
		return false
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return true
		}
		if len(m) > 0 && !truthy(m["#error"]) && !truthy(m["error"]) {
			return true
		}
	}
	return false
}

func truthy(v any) bool { return v != nil && v != false && v != "" && v != 0.0 }
