package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
)

func zipped(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func bigBody(o *Options) { o.MaxBodyBytes = 32 << 20 }

// An input that is too large for a cache key runs each time, as it was sent.
func TestLargeInputRunsUncached(t *testing.T) {
	e := newEnv(t, bigBody)
	a := e.caller("Alpha")
	doc := "[" + strings.Repeat("[],", 32<<20/3-1) + "[]]"
	body := zipped(t, doc)
	for range 2 {
		r := a.wantCache("BYPASS", runs1, body, "Content-Encoding", "gzip")
		if r.header.Get(runHeader) == "" || r.id(t) == "" {
			t.Errorf("%v", r.header)
		}
	}
	a.wantCache("BYPASS", sync1, body, "Content-Encoding", "gzip")
	e.wantRuns(3)
	if got := e.upstream(0).Body; string(got) != doc {
		t.Errorf("upstream got %d bytes, want %d", len(got), len(doc))
	}
	if n := e.count("SELECT count(*) FROM cache_entries"); n != 0 {
		t.Errorf("%d cache entries", n)
	}
}

func TestInputsThatDifferDoNotShareARun(t *testing.T) {
	for name, pair := range map[string][2][2]string{
		"charset":    {{"application/json", `{"a":"é"}`}, {"application/json; charset=iso-8859-1", `{"a":"é"}`}},
		"names":      {{"application/json", `{"a":1,"a":2}`}, {"application/json", `{"a":2}`}},
		"surrogates": {{"application/json", `{"a":"\uD800"}`}, {"application/json", `{"a":"\uD801"}`}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, b := e.caller("Alpha"), e.caller("Beta")
			for _, in := range pair {
				a.wantCache("MISS", runs1, in[1], "Content-Type", in[0])
				b.wantCache("HIT", runs1, in[1], "Content-Type", in[0])
			}
			e.wantRuns(2)
		})
	}
}

// reads counts how often a request body was read.
type reads struct {
	io.Reader
	n int
}

func (r *reads) Read(p []byte) (int, error) { r.n++; return r.Reader.Read(p) }

// post calls the handler directly, so that the test sees what it reads.
func (c *caller) post(ctx context.Context, path, body string, header ...string) (*httptest.ResponseRecorder, int) {
	in := &reads{Reader: strings.NewReader(body)}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, in)
	r.Header.Set("Authorization", "Bearer "+c.key)
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	c.env.h.ServeHTTP(w, r)
	return w, in.n
}

func TestNothingLeftIsRefusedBeforeTheInputIsRead(t *testing.T) {
	set := func(sql string) func(*env, *caller) {
		return func(e *env, c *caller) {
			if _, err := e.store.Pool.Exec(e.ctx, sql, c.keyID); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	const spent = "(SELECT sum(reserved_micros) FROM runs WHERE api_key_id = $1)"
	for name, v := range map[string]struct {
		spoil func(*env, *caller)
		kind  string // empty when the key still works
	}{
		"nothing left":    {set("UPDATE api_keys SET max_spend_micros = " + spent + " WHERE id = $1"), "token-limit-reached"},
		"overspent":       {set("UPDATE api_keys SET max_spend_micros = 1 WHERE id = $1"), "token-limit-reached"},
		"a little left":   {set("UPDATE api_keys SET max_spend_micros = " + spent + " + 1 WHERE id = $1"), ""},
		"month is over":   {set("UPDATE accounts SET spend_limit_micros = " + spent + " WHERE id = (SELECT account_id FROM api_keys WHERE id = $1)"), "spend-limit-reached"},
		"no month at all": {set("UPDATE accounts SET spend_limit_micros = 0 WHERE id = (SELECT account_id FROM api_keys WHERE id = $1)"), "spend-limit-reached"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.finishesAfter(-1) // so that the run holds its limit
			c := e.caller("Alpha").limited(50_000_000, 0)
			c.want(201, "POST", runs1, `{"q":1}`)
			v.spoil(e, c)
			for _, path := range []string{runs1, sync1} {
				if v.kind == "" && path == sync1 {
					continue // it would wait for the run
				}
				for _, header := range [][]string{nil, {"Cache-Control", "no-store"}} {
					if v.kind == "" && header != nil {
						continue
					}
					// The first run is in the cache for this input.
					w, n := c.post(e.ctx, path, `{"q":1}`, header...)
					if v.kind == "" {
						if w.Code != 201 || w.Header().Get(cacheHeader) != cacheHit {
							t.Errorf("%d %s %v", w.Code, w.Body, w.Header())
						}
						continue
					}
					if w.Code != 402 || !strings.Contains(w.Body.String(), v.kind) {
						t.Errorf("%s %v: %d %s", path, header, w.Code, w.Body)
					}
					if n != 0 {
						t.Errorf("%s %v: the input was read", path, header)
					}
				}
			}
			e.wantRuns(1)
		})
	}
}

// A one-off token has an account of its own, but the month of its pool.
func TestPoolWithoutMoneyRefusesItsTokens(t *testing.T) {
	e := newEnv(t)
	pool := e.caller("Pool")
	if _, err := e.store.Pool.Exec(e.ctx, "UPDATE accounts SET token_org_id = 'org_example', spend_limit_micros = 0 WHERE id = $1", pool.account); err != nil {
		t.Fatal(err)
	}
	k, plain, err := store.IssueKey(e.ctx, e.store.Pool, store.NewKey{AccountID: pool.account, Name: "token"})
	if err != nil || k == nil {
		t.Fatal(err)
	}
	c := &caller{env: e, account: k.AccountID, keyID: k.ID, key: plain}
	if w, n := c.post(e.ctx, runs1, "{}"); w.Code != 402 || n != 0 {
		t.Errorf("%d %s, %d reads", w.Code, w.Body, n)
	}
}

// busy takes every place for computing keys and returns a function that frees
// one.
func (e *env) busy() func() {
	for range cap(e.h.keying) {
		e.h.keying <- struct{}{}
	}
	return func() { <-e.h.keying }
}

func TestKeysAreComputedAFewAtATime(t *testing.T) {
	e := newEnv(t)
	if n := cap(e.h.keying); n != maxKeying {
		t.Fatalf("%d places", n)
	}
	e.finishesAfter(500 * time.Millisecond) // so that the others can join
	a := e.caller("Alpha")
	free := e.busy()
	// These need no key, so they need no place.
	a.wantCache("BYPASS", runs1, "{}", "Cache-Control", "no-store")
	broke := a.limited(1, 0)
	if _, err := e.store.Pool.Exec(e.ctx, "INSERT INTO runs (account_id, api_key_id, actor_id, state, start_token, reserved_micros) VALUES ($1, $2, 'actPublic1', 'uncertain', 'example', 1)", broke.account, broke.keyID); err != nil {
		t.Fatal(err)
	}
	broke.want(402, "POST", runs1, "{}")

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if r, err := a.try("POST", runs1, `{"n":1}`); err != nil || r.status != 201 {
				t.Errorf("%d %s %v", r.status, r.body, err)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	e.wantRuns(1)
	// One free place is enough for all of them.
	free()
	wg.Wait()
	e.wantRuns(2)
	if n := len(e.h.keying); n != maxKeying-1 {
		t.Errorf("%d places taken, want %d", n, maxKeying-1)
	}
}

func TestWaitingForAPlaceEndsWithTheRequest(t *testing.T) {
	e := newEnv(t, oneSecond)
	a := e.caller("Alpha")
	e.busy()
	ctx, cancel := context.WithTimeout(e.ctx, 100*time.Millisecond)
	defer cancel()
	if w, _ := a.post(ctx, runs1, "{}"); w.Code != statusClientClosed {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	a.want(408, "POST", sync1, "{}")
	e.wantRuns(0)
	if n := e.count("SELECT count(*) FROM runs"); n != 0 {
		t.Errorf("%d runs recorded", n)
	}
	if n := len(e.h.keying); n != maxKeying {
		t.Errorf("%d places taken, want %d", n, maxKeying)
	}
}

// The sign-in came first, so these can have changed since.
func TestRoomIsReadAgain(t *testing.T) {
	e := newEnv(t)
	c := e.caller("Alpha").limited(1_000_000, 0)
	check := func(want error) {
		t.Helper()
		if err := e.h.Runs.CheckRoom(e.ctx, c.account, c.keyID); !errors.Is(err, want) {
			t.Errorf("%v, want %v", err, want)
		}
	}
	check(nil)
	if err := e.store.RevokeAPIKey(e.ctx, c.keyID); err != nil {
		t.Fatal(err)
	}
	check(runs.ErrKeyEnded)
	if err := e.store.SuspendAccount(e.ctx, c.account, "manual"); err != nil {
		t.Fatal(err)
	}
	check(runs.ErrSuspended)
}
