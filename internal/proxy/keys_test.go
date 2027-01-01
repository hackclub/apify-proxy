package proxy

import (
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

const signedURL = "recordPublicUrl"

// reader returns a run of one tenant and another tenant who may read it.
func (e *env) reader() (owner, reader *caller, run fakeapify.Run) {
	e.t.Helper()
	owner, reader = e.caller("Alpha"), e.caller("Beta")
	run = owner.adopt(e.fake.Start("actPublic1", "", "0.02"))
	for kind, id := range map[string]string{tenant.GrantRun: run.ID, "key-value-store": run.Store} {
		if err := tenant.Grant(e.ctx, e.store.Pool, reader.account, kind, id); err != nil {
			e.t.Fatal(err)
		}
	}
	return owner, reader, run
}

// A signed URL works without the proxy, also after the access has ended.
func TestKeyListingHidesSignedURLsFromReaders(t *testing.T) {
	e := newEnv(t)
	a, b, run := e.reader()
	a.want(201, "PUT", "/v2/key-value-stores/"+run.Store+"/records/SECOND", `"<&>"`)
	for _, path := range []string{
		"/v2/key-value-stores/" + run.Store + "/keys", "/v2/actor-runs/" + run.ID + "/key-value-store/keys",
		"/v2/key-value-stores/" + run.Store + "/%6Beys",
	} {
		own := a.want(200, "GET", path, "").items(t)
		if len(own) < 2 {
			t.Fatalf("%s: %v", path, own)
		}
		for _, k := range own {
			if k[signedURL] == nil {
				t.Errorf("%s: the owner does not see %s: %v", path, signedURL, k)
			}
		}
		r := b.want(200, "GET", path, "", "Accept-Encoding", "gzip")
		if strings.Contains(r.body, signedURL) || strings.Contains(r.body, "api.example.com") {
			t.Errorf("%s reveals a signed URL: %s", path, r.body)
		}
		items := r.items(t)
		if len(items) != len(own) {
			t.Fatalf("%s: %d keys, want %d", path, len(items), len(own))
		}
		for i, k := range items {
			if k["key"] != own[i]["key"] || k["size"] != own[i]["size"] {
				t.Errorf("%s: %v, want %v", path, k, own[i])
			}
		}
	}
	// The query still reaches Apify, so pages work.
	page := b.want(200, "GET", "/v2/key-value-stores/"+run.Store+"/keys?limit=1", "")
	if strings.Contains(page.body, signedURL) {
		t.Errorf("%s", page.body)
	}
	next, _ := page.data(t)["nextExclusiveStartKey"].(string)
	if len(page.items(t)) != 1 || next == "" || page.data(t)["isTruncated"] != true {
		t.Fatalf("%s", page.body)
	}
	if last := b.want(200, "GET", "/v2/key-value-stores/"+run.Store+"/keys?limit=100&exclusiveStartKey="+next, ""); strings.Contains(last.body, signedURL) || len(last.items(t)) == 0 {
		t.Errorf("%s", last.body)
	}
}

func TestKeyListingHidesSignedURLsAfterACacheHit(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	b.wantCache("HIT", runs1, "{}")
	path := "/v2/key-value-stores/" + e.upstream(0).Store + "/keys"
	if r := b.want(200, "GET", path, ""); strings.Contains(r.body, signedURL) || len(r.items(t)) == 0 {
		t.Errorf("%s", r.body)
	}
	if r := a.want(200, "GET", path, ""); !strings.Contains(r.body, signedURL) {
		t.Errorf("%s", r.body)
	}
}

// What cannot be edited is not sent to a reader.
func TestUnreadableKeyListing(t *testing.T) {
	e := newEnv(t)
	a, b, run := e.reader()
	path := "/v2/key-value-stores/" + run.Store + "/keys"
	const item = `{"key":"k","recordPublicUrl":"https://api.example.com/signed"}`
	for name, c := range map[string]struct {
		body   string
		status int
		want   string // in the answer to the reader
	}{
		"not JSON":           {`recordPublicUrl https://api.example.com/signed`, 503, "proxy-unavailable"},
		"cut off":            {`{"data":{"items":[` + item, 503, "proxy-unavailable"},
		"empty":              {``, 503, "proxy-unavailable"},
		"no data":            {`{"items":[` + item + `]}`, 503, "proxy-unavailable"},
		"data is a list":     {`{"data":[` + item + `]}`, 503, "proxy-unavailable"},
		"items is an object": {`{"data":{"count":1,"items":{"k":` + item + `}}}`, 200, `{"data":{"count":1}}`},
		"items is null":      {`{"data":{"items":null}}`, 200, `{"data":{"items":null}}`},
		"no items":           {`{"data":{"items":[]}}`, 200, `{"data":{"items":[]}}`},
		"odd items":          {`{"data":{"items":["https://api.example.com/signed",[` + item + `],` + item + `]}}`, 200, `{"data":{"items":[{"key":"k"}]}}`},
		"more after the end": {`{"data":{"items":[` + item + `]}}` + item, 200, `{"data":{"items":[{"key":"k"}]}}`},
		"large number":       {`{"data":{"items":[{"key":"k","size":9007199254740993}]}}`, 200, `9007199254740993`},
		"error":              {`{"error":{"type":"record-not-found"}}`, 404, `record-not-found`},
	} {
		t.Run(name, func(t *testing.T) {
			upstream := 200
			if c.status == 404 {
				upstream = 404
			}
			answerWith(e, upstream, c.body)
			r := b.do("GET", path, "")
			if r.status != c.status || strings.Contains(r.body, "api.example.com") || !strings.Contains(r.body, c.want) {
				t.Errorf("%d %s, want %d %s", r.status, r.body, c.status, c.want)
			}
			if own := a.do("GET", path, ""); own.body != c.body {
				t.Errorf("the owner got %q, want the answer unchanged", own.body)
			}
		})
	}
}

// Without a record of the owner there is no access at all.
func TestKeyListingWithoutAnOwner(t *testing.T) {
	e := newEnv(t)
	a, b, run := e.reader()
	if _, err := e.store.Pool.Exec(e.ctx, "DELETE FROM resources WHERE id = $1", run.Store); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*caller{a, b} {
		c.want(404, "GET", "/v2/key-value-stores/"+run.Store+"/keys", "")
	}
}
