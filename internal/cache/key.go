// Package cache finds finished or running runs that answer a new request.
package cache

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/andybalholm/brotli"

	"github.com/hackclub/apify-proxy/internal/apify"
)

// ItemParams are the query parameters that shape dataset items.
var ItemParams = []string{"format", "clean", "offset", "limit", "fields", "outputFields",
	"omit", "unwind", "flatten", "desc", "attachment", "delimiter", "bom", "xmlRoot", "xmlRow", "skipHeaderRow", "skipHidden",
	"skipEmpty", "simplified", "view", "skipFailedPages", "feedTitle", "feedDescription"}

// outputParams shape the answer but not the run.
var outputParams = append([]string{"waitForFinish", "outputRecordKey"}, ItemParams...)

// MaxInput is the largest decoded input that gets a key. It bounds the memory
// and the time that a key takes, since a small compressed body can decode to a
// document of any size.
const MaxInput = 256 << 10

// Key returns the SHA-256 that identifies equal starts. It reports false when
// the request cannot be compared safely, or when its input is larger than
// maxDecoded or MaxInput. Unknown query parameters count as part of the start.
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
	for _, part := range []string{"v2", url.QueryEscape(target), options.Encode()} {
		_, _ = io.WriteString(h, part+"\x00")
	}
	_, _ = h.Write(input)
	return h.Sum(nil), true
}

// canonicalInput hashes the input so that equal JSON documents agree. It reports
// false for an input that is too large or that it cannot decode.
func canonicalInput(header http.Header, body []byte, limit int64) ([]byte, bool) {
	limit = min(limit, MaxInput)
	// A stream can hold any number of empty parts, so its own size counts too.
	if int64(len(body)) > limit || len(header.Values("Content-Encoding")) > 1 {
		return nil, false
	}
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
	if !plainJSON(header) {
		// Whatever else the type says can change what the bytes mean.
		kind = "raw " + strings.Join(header.Values("Content-Type"), "\n")
	} else if doc, ok := canonicalJSON(plain); ok {
		plain, kind = doc, "json"
	}
	sum := sha256.New()
	_, _ = io.WriteString(sum, kind+"\x00")
	_, _ = sum.Write(plain)
	return sum.Sum(nil), true
}

// plainJSON reports whether the input is declared as JSON in UTF-8, or not at
// all.
func plainJSON(header http.Header) bool {
	values := header.Values("Content-Type")
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return true
	}
	// Not every server knows the extended form "charset*=".
	if len(values) > 1 || strings.Contains(values[0], "*") {
		return false
	}
	media, params, err := mime.ParseMediaType(values[0])
	if err != nil || media != "application/json" {
		return false
	}
	charset, ok := params["charset"]
	return len(params) == 0 || (len(params) == 1 && ok && strings.EqualFold(charset, "utf-8"))
}

// canonicalJSON sorts object names, removes spacing and writes each string in
// one way. Numbers keep their exact text. It refuses what parsers read
// differently or repair, because unequal documents could then agree: repeated
// names, surrogates without a partner and invalid UTF-8.
func canonicalJSON(b []byte) ([]byte, bool) {
	v := jsontext.Value(b).Clone()
	err := v.Format(jsontext.AllowDuplicateNames(false), jsontext.AllowInvalidUTF8(false), jsontext.ReorderRawObjects(true))
	return v, err == nil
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
