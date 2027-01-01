package cache

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

// maxBody is the default of MAX_BODY_BYTES.
const maxBody = 32 << 20

// inputKey is the key of one input for an otherwise equal start.
func inputKey(t *testing.T, contentType, body string) string {
	t.Helper()
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	k, ok := Key("act1", nil, h, []byte(body), maxBody)
	if !ok {
		t.Fatalf("no key for %s %q", contentType, body)
	}
	return string(k)
}

const jsonType = "application/json"

func TestDifferentInputsHaveDifferentKeys(t *testing.T) {
	type input struct{ contentType, body string }
	j := func(body string) input { return input{jsonType, body} }
	for name, group := range map[string][]input{
		"charset": {
			j(`{"a":"é"}`),
			{"application/json; charset=iso-8859-1", `{"a":"é"}`},
			{"application/json; charset=latin1", `{"a":"é"}`},
			{"application/json; charset=utf-16", `{"a":"é"}`},
			{"application/json; charset=", `{"a":"é"}`},
			{"application/json; charset", `{"a":"é"}`},
			{"application/json; charset=utf-8; charset=latin1", `{"a":"é"}`},
			{"application/json; charset*=latin1''utf-8", `{"a":"é"}`},
			{"application/json; version=2", `{"a":"é"}`},
			{"text/plain; charset=utf-8", `{"a":"é"}`},
			{"text/plain; charset=latin1", `{"a":"é"}`},
		},
		"charset of broken JSON": {
			j(`{"a":`), {"application/json; charset=latin1", `{"a":`}, {"application/json; charset=utf-16", `{"a":`},
		},
		"repeated names":        {j(`{"a":1,"a":2}`), j(`{"a":2,"a":1}`), j(`{"a":1}`), j(`{"a":2}`), j(`{"a":2,"a":2}`)},
		"nested repeated names": {j(`{"a":{"b":1,"b":2}}`), j(`{"a":{"b":2}}`), j(`{"a":{"b":2,"b":1}}`)},
		"repeated in an array":  {j(`[{"b":1,"b":2}]`), j(`[{"b":2}]`)},
		"escaped repeated name": {j(`{"a":1,"\u0061":2}`), j(`{"a":2}`), j(`{"a":1,"a":2}`), j(`{"\u0061":1,"a":2}`)},
		"lone surrogates": {
			j(`"\uD800"`), j(`"\uD801"`), j(`"\uDC00"`), j(`"\uDC01"`), j(`"\uFFFD"`),
		},
		"swapped surrogates":      {j(`"\uDC00\uD800"`), j(`"\uFFFD\uFFFD"`), j(`"\uD800\uDC00"`)},
		"surrogate after a pair":  {j(`"\uD83D\uDE00\uD800"`), j(`"\uD83D\uDE00\uFFFD"`), j(`"\uD83D\uDE00\uD801"`)},
		"surrogates in names":     {j(`{"\uD800":1}`), j(`{"\uD801":1}`), j(`{"\uFFFD":1}`)},
		"invalid UTF-8":           {j("\"\xff\""), j("\"\xfe\""), j(`"\uFFFD"`)},
		"byte order mark":         {j("\xef\xbb\xbf{}"), j("{}")},
		"trailing data":           {j(`{}`), j(`{} {}`), j(`{} x`), j(`{},`)},
		"empty and close to it":   {j(``), j(`{}`), j(`[]`), j(`null`), j(`""`)},
		"spelling of a number":    {j(`1`), j(`1.0`), j(`1e0`), j(`-0`), j(`0`)},
		"text that looks like it": {j(`"1"`), j(`1`), j(`"true"`), j(`true`)},
	} {
		seen := map[string]input{}
		for _, in := range group {
			k := inputKey(t, in.contentType, in.body)
			if other, dup := seen[k]; dup {
				t.Errorf("%s: %q and %q share a key", name, in, other)
			}
			seen[k] = in
		}
	}
}

func TestEqualJSONSharesAKey(t *testing.T) {
	for name, group := range map[string][]string{
		"spaces and order": {`{"a":1,"b":{"c":[1,2],"d":null}}`, " {\n\t\"b\" : {\"d\":null, \"c\":[1, 2]},\r\n \"a\":1 } \n"},
		"escapes":          {`{"a":"</é"}`, `{"\u0061":"\u003c\/\u00e9"}`, `{"a":"\u003C/\u00E9"}`},
		"emoji":            {`{"a":"😀"}`, `{"a":"\uD83D\uDE00"}`, `{"a":"\ud83d\ude00"}`},
		"separators":       {"\"\u2028\"", `"\u2028"`},
		"replacement":      {`"\uFFFD"`, "\"\uFFFD\""},
		"control":          {`"\n"`, `"\u000a"`, `"\u000A"`},
	} {
		want := inputKey(t, jsonType, group[0])
		for _, body := range group {
			for _, contentType := range []string{"", jsonType, "Application/JSON", "application/json; charset=utf-8", "application/json;charset=UTF-8", `application/json ; Charset="Utf-8"`} {
				if inputKey(t, contentType, body) != want {
					t.Errorf("%s: %s %q has its own key", name, contentType, body)
				}
			}
		}
	}
}

// Go sends every value of a header on, so a second one can change the meaning.
func TestRepeatedHeadersAreKeptApart(t *testing.T) {
	body := []byte(`{"a":1}`)
	plain, _ := Key("act1", nil, http.Header{"Content-Type": {jsonType}}, body, maxBody)
	two, ok := Key("act1", nil, http.Header{"Content-Type": {jsonType, "application/json; charset=utf-16"}}, body, maxBody)
	if ok && bytes.Equal(plain, two) {
		t.Error("the second Content-Type is ignored")
	}
	if _, ok := Key("act1", nil, http.Header{"Content-Encoding": {"gzip", "br"}}, zipped("{}"), maxBody); ok {
		t.Error("the second Content-Encoding is ignored")
	}
}

func repeated(part string, size int, encode func(*bytes.Buffer) interface {
	Write([]byte) (int, error)
	Close() error
}) []byte {
	var b bytes.Buffer
	w := encode(&b)
	chunk := bytes.Repeat([]byte(part), 1+(1<<16)/len(part))
	_, _ = w.Write([]byte("["))
	for n := 0; n < size-len(chunk); n += len(chunk) {
		_, _ = w.Write(chunk)
	}
	_, _ = w.Write([]byte("[]]"))
	_ = w.Close()
	return b.Bytes()
}

type encoder = interface {
	Write([]byte) (int, error)
	Close() error
}

func gzipTo(b *bytes.Buffer) encoder { return gzip.NewWriter(b) }

func brotliTo(b *bytes.Buffer) encoder {
	return brotli.NewWriterOptions(b, brotli.WriterOptions{Quality: 5, LGWin: 24})
}

// Everything allocated along the way counts here, so the heap is never larger.
// The limits include the 16 MiB window that a brotli stream can ask for.
func TestMemoryOfAKeyIsBounded(t *testing.T) {
	const limit = 32 << 20
	names := func(n int) []byte {
		var b strings.Builder
		b.WriteByte('{')
		for i := 0; b.Len() < n-20; i++ {
			fmt.Fprintf(&b, `"%x":0,`, 1<<24-i)
		}
		b.WriteString(`"z":0}`)
		return []byte(b.String())
	}
	for _, c := range []struct {
		name, encoding string
		body           []byte
		key            bool
	}{
		{"32 MiB of empty arrays, gzip", "gzip", repeated("[],", maxBody, gzipTo), false},
		{"32 MiB of empty arrays, brotli", "br", repeated("[],", maxBody, brotliTo), false},
		{"32 MiB of empty objects, gzip", "gzip", repeated("{},", maxBody, gzipTo), false},
		{"32 MiB of brackets, gzip", "gzip", zipped(strings.Repeat("[", maxBody)), false},
		{"32 MiB of empty arrays, plain", "", []byte("[" + strings.Repeat("[],", maxBody/3-1) + "[]]"), false},
		{"32 MiB of empty gzip members", "gzip", bytes.Repeat(zipped(""), maxBody/len(zipped(""))), false},
		{"small empty arrays, gzip", "gzip", repeated("[],", 200<<10, gzipTo), true},
		{"small with many names", "", names(250 << 10), true},
		{"small and too deep", "", []byte(strings.Repeat("[", 100<<10)), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{"Content-Type": {jsonType}, "Content-Encoding": {c.encoding}}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, ok := Key("act1", nil, h, c.body, maxBody)
			runtime.ReadMemStats(&after)
			if n := after.TotalAlloc - before.TotalAlloc; n > limit {
				t.Errorf("%d KiB allocated for %d bytes of input", n>>10, len(c.body))
			}
			if ok != c.key {
				t.Errorf("key: %v, want %v", ok, c.key)
			}
		})
	}
}

func TestOnlySmallInputsGetAKey(t *testing.T) {
	document := func(n int) string { return `"` + strings.Repeat("x", n-2) + `"` }
	for _, v := range []struct {
		size, maxDecoded int
		want             bool
	}{
		{MaxInput - 1, maxBody, true}, {MaxInput, maxBody, true}, {MaxInput + 1, maxBody, false},
		{1024, 1024, true}, {1025, 1024, false}, // an operator can allow less
	} {
		doc := document(v.size)
		for encoding, body := range map[string][]byte{"": []byte(doc), "gzip": zipped(doc), "br": brotlied(doc)} {
			h := http.Header{"Content-Type": {jsonType}, "Content-Encoding": {encoding}}
			if _, ok := Key("act1", nil, h, body, int64(v.maxDecoded)); ok != v.want {
				t.Errorf("%d bytes, %d allowed, encoding %q: key %v, want %v", v.size, v.maxDecoded, encoding, ok, v.want)
			}
		}
	}
}

func TestDamagedStreamsGetNoKey(t *testing.T) {
	const doc = `{"a":1}`
	wrong := zipped(doc)
	wrong[len(wrong)-8] ^= 1 // the checksum
	for name, v := range map[string]struct {
		encoding string
		body     []byte
	}{
		"gzip without its end":     {"gzip", zipped(doc)[:len(zipped(doc))-4]},
		"gzip with a bad checksum": {"gzip", wrong},
		"gzip and more":            {"gzip", append(zipped(doc), "more"...)},
		"empty gzip":               {"gzip", nil},
		"brotli without its end":   {"br", brotlied(doc)[:len(brotlied(doc))-2]},
		"brotli and more":          {"br", append(brotlied(doc), "more"...)},
		"empty brotli":             {"br", nil},
		"two encodings":            {"gzip, br", zipped(doc)},
		"deflate":                  {"deflate", []byte(doc)},
	} {
		if _, ok := Key("act1", nil, http.Header{"Content-Type": {jsonType}, "Content-Encoding": {v.encoding}}, v.body, maxBody); ok {
			t.Errorf("%s got a key", name)
		}
	}
	// Two members are one stream.
	k, ok := Key("act1", nil, http.Header{"Content-Type": {jsonType}, "Content-Encoding": {"gzip"}}, append(zipped(`{"a"`), zipped(`:1}`)...), maxBody)
	if !ok || string(k) != inputKey(t, jsonType, doc) {
		t.Error("a gzip stream with two members has another key")
	}
}
