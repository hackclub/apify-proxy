package cache

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/url"
	"testing"

	"github.com/andybalholm/brotli"
)

func zipped(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.Bytes()
}

func brotlied(s string) []byte {
	var b bytes.Buffer
	w := brotli.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.Bytes()
}

func TestKey(t *testing.T) {
	type in struct {
		target, query, ctype, encoding string
		body                           []byte
	}
	base := in{"act1", "memory=512", "application/json", "", []byte(`{"a":1,"b":{"c":[1,2],"d":"x"}}`)}
	with := func(f func(*in)) in { v := base; f(&v); return v }
	key := func(t *testing.T, v in) string {
		t.Helper()
		q, err := url.ParseQuery(v.query)
		if err != nil {
			t.Fatal(err)
		}
		h := http.Header{}
		h.Set("Content-Type", v.ctype)
		if v.encoding != "" {
			h.Set("Content-Encoding", v.encoding)
		}
		k, ok := Key(v.target, q, h, v.body, 1<<20)
		if !ok || len(k) != 32 {
			t.Fatalf("no key for %+v", v)
		}
		return string(k)
	}
	want := key(t, base)
	reordered := `{ "b": {"d":"\u0078","c":[1,2]}, "a":1 }`
	for name, v := range map[string]in{
		"key order and spaces": with(func(v *in) { v.body = []byte(reordered) }),
		"gzip":                 with(func(v *in) { v.body, v.encoding = zipped(reordered), "gzip" }),
		"brotli":               with(func(v *in) { v.body, v.encoding = brotlied(reordered), "br" }),
		"charset":              with(func(v *in) { v.ctype = "application/json; charset=utf-8" }),
		"output format":        with(func(v *in) { v.query = "memory=512&format=csv&limit=5&clean=1&outputRecordKey=X&waitForFinish=3" }),
	} {
		if key(t, v) != want {
			t.Errorf("%s changed the key", name)
		}
	}
	seen := map[string]string{want: "base"}
	for name, v := range map[string]in{
		"actor":         with(func(v *in) { v.target = "act2" }),
		"memory":        with(func(v *in) { v.query = "memory=1024" }),
		"unknown param": with(func(v *in) { v.query = "memory=512&somethingNew=1" }),
		"build":         with(func(v *in) { v.query = "memory=512&build=beta" }),
		"value":         with(func(v *in) { v.body = []byte(`{"a":2,"b":{"c":[1,2],"d":"x"}}`) }),
		"array order":   with(func(v *in) { v.body = []byte(`{"a":1,"b":{"c":[2,1],"d":"x"}}`) }),
		"big number":    with(func(v *in) { v.body = []byte(`{"id":9007199254740992}`) }),
		"bigger number": with(func(v *in) { v.body = []byte(`{"id":9007199254740993}`) }),
		"no body":       with(func(v *in) { v.body = nil }),
		"empty object":  with(func(v *in) { v.body = []byte(`{}`) }),
		"broken json":   with(func(v *in) { v.body = []byte(`{"a":1`) }),
		"trailing data": with(func(v *in) { v.body = []byte(`{"a":1}{"b":2}`) }),
		"text":          with(func(v *in) { v.ctype, v.body = "text/plain", []byte(`{}`) }),
	} {
		k := key(t, v)
		if other, dup := seen[k]; dup {
			t.Errorf("%s and %s share a key", name, other)
		}
		seen[k] = name
	}
	for name, v := range map[string]in{
		"corrupt gzip":     with(func(v *in) { v.encoding = "gzip" }),
		"unknown encoding": with(func(v *in) { v.encoding = "zstd" }),
		"gzip bomb":        with(func(v *in) { v.encoding, v.body = "gzip", zipped(string(make([]byte, 2<<20))) }),
	} {
		q, _ := url.ParseQuery(v.query)
		if _, ok := Key(v.target, q, http.Header{"Content-Type": {v.ctype}, "Content-Encoding": {v.encoding}}, v.body, 1<<20); ok {
			t.Errorf("%s got a cache key", name)
		}
	}
}

func TestUsefulItems(t *testing.T) {
	for body, want := range map[string]bool{
		`[]`:                                  false,
		``:                                    false,
		`{"error":{}}`:                        false,
		`[{"#error":true,"url":"x"}]`:         false,
		`[{"error":"blocked"},{"error":"x"}]`: false,
		`[{"error":"blocked"},{"title":"x"}]`: true,
		`[{"error":null,"title":"x"}]`:        true,
		`[{"error":"","title":"x"}]`:          true,
		`[{"error":false,"title":"x"}]`:       true,
		`["plain"]`:                           true,
		`[{}]`:                                false,
	} {
		if got := useful([]byte(body)); got != want {
			t.Errorf("useful(%s) = %v", body, got)
		}
	}
}
