package proxy

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

func (e *env) posts() (n int) {
	for _, r := range e.fake.Requests() {
		if r.Method == "POST" {
			n++
		}
	}
	return n
}

func (e *env) claims() (n int) {
	e.t.Helper()
	if err := e.store.Pool.QueryRow(e.ctx, "SELECT count(*) FROM storage_claims").Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.store.Pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func isLookup(r *http.Request) bool { return r.Method == "GET" && strings.Contains(r.URL.Path, "~") }

func TestUnclearLookupSendsNoCreate(t *testing.T) {
	for name, answer := range map[string]func(w http.ResponseWriter, r *http.Request) bool{
		"lookup 500": func(w http.ResponseWriter, _ *http.Request) bool {
			fakeapify.Fail(w, 500, "internal-error")
			return true
		},
		"lookup 403": func(w http.ResponseWriter, _ *http.Request) bool { fakeapify.Fail(w, 403, "x"); return true },
		"lookup 429": func(w http.ResponseWriter, _ *http.Request) bool {
			fakeapify.Fail(w, 429, "rate-limit-exceeded")
			return true
		},
		"other 404": func(w http.ResponseWriter, _ *http.Request) bool { http.Error(w, "no route", 404); return true },
		"other kind 404": func(w http.ResponseWriter, _ *http.Request) bool {
			fakeapify.Fail(w, 404, "page-not-found")
			return true
		},
		"malformed":       func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte(`{"data":`)); return true },
		"no id":           func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte(`{"data":{}}`)); return true },
		"no content":      func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(204); return true },
		"connection lost": func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) },
		"no date": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header()["Date"] = nil
			fakeapify.Fail(w, 404, "record-not-found")
			return true
		},
		"bad date": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Date", "today")
			fakeapify.Fail(w, 404, "record-not-found")
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool { return isLookup(r) && answer(w, r) }
			a.want(409, "POST", "/v2/datasets?name=shop", "")
			if e.posts() != 0 || e.claims() != 0 {
				t.Errorf("%d creates, %d claims", e.posts(), e.claims())
			}
			e.fake.Change(func() { e.fake.Intercept = nil })
			a.want(201, "POST", "/v2/datasets?name=shop", "")
		})
	}
	for name, body := range map[string]string{"no username": `{"data":{"proxy":{}}}`, "no user": `{}`} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v2/users/me" {
					_, _ = w.Write([]byte(body))
					return true
				}
				return false
			}
			e.caller("Alpha").want(409, "POST", "/v2/datasets?name=shop", "")
			if e.posts() != 0 {
				t.Error("created without a lookup")
			}
		})
	}
}

// The lookup misses a storage of somebody else, or it is made right after.
func TestOnlyAStorageMadeAfterTheLookupIsAccepted(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	for name, c := range map[string]struct {
		upstream     int
		got, created string
		want         int
	}{
		"same time":   {201, "shop", stamp(at), 201},
		"later":       {201, "shop", stamp(at.Add(time.Second)), 201},
		"1 ms older":  {201, "shop", stamp(at.Add(-time.Millisecond)), 409},
		"5 s older":   {201, "shop", stamp(at.Add(-5 * time.Second)), 409},
		"existing":    {200, "shop", stamp(at.Add(time.Second)), 409},
		"no time":     {201, "shop", "null", 409},
		"empty time":  {201, "shop", `""`, 409},
		"zero time":   {201, "shop", `"0001-01-01T00:00:00Z"`, 409},
		"bad time":    {201, "shop", `"yesterday"`, 409},
		"number":      {201, "shop", "1767225600000", 409},
		"other case":  {201, "Shop", stamp(at.Add(time.Second)), 409},
		"unnamed":     {201, "", stamp(at.Add(time.Second)), 409},
		"broken JSON": {201, "shop", "", 409},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case isLookup(r):
					w.Header().Set("Date", at.Format(http.TimeFormat))
					fakeapify.Fail(w, 404, "record-not-found")
				case r.Method == "POST":
					answerStorage(w, c.upstream, "stOther", c.got, c.created)
				default:
					return false
				}
				return true
			}
			a.want(c.want, "POST", "/v2/datasets?name=shop", "")
			if c.want == 409 {
				a.unreadable("dataset", "shop", "stOther")
			} else if items := a.want(200, "GET", "/v2/datasets", "").items(t); len(items) != 1 || items[0]["id"] != "stOther" {
				t.Errorf("%v", items)
			}
		})
	}
}

func TestOwnerRepeatsWithoutALookup(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	for _, kind := range storageKinds {
		path := "/v2/" + kind + "s?name=shop"
		id := a.want(201, "POST", path, "").id(t)
		e.fake.Change(func() {
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if isLookup(r) {
					fakeapify.Fail(w, 500, "internal-error")
				}
				return isLookup(r)
			}
		})
		if again := a.want(201, "POST", path, "").id(t); again != id {
			t.Errorf("%s, want %s", again, id)
		}
		b.want(409, "POST", path, "")
		e.fake.Change(func() { e.fake.Intercept = nil })
		// Once it is deleted, the name is free for anybody.
		a.want(204, "DELETE", "/v2/"+kind+"s/"+id, "")
		next := b.want(201, "POST", path, "").id(t)
		a.refused(kind, "shop", next)
	}
}

func TestOwnStorageRenamedElsewhere(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	id := a.want(201, "POST", "/v2/datasets?name=old", "").id(t)
	e.exec("UPDATE resources SET name = 'older' WHERE id = $1", id)
	b.refused("dataset", "old", id)
	if got := a.want(201, "POST", "/v2/datasets?name=old", "").id(t); got != id {
		t.Errorf("%s, want %s", got, id)
	}
	a.want(200, "GET", "/v2/datasets/shared~old", "")
}

func TestOneAccountCreatesTheSameNameAtOnce(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	e.fake.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if isLookup(r) {
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			r, err := a.try("POST", "/v2/datasets?name=shop", "")
			if err != nil || r.status != 201 {
				t.Errorf("%d %s %v", r.status, r.body, err)
				return
			}
			ids[i] = r.id(t)
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("%v", ids)
		}
	}
	if e.claims() != 0 {
		t.Error("a claim is left")
	}
}

func TestManyAccountsCreateManyNamesAtOnce(t *testing.T) {
	e := newEnv(t)
	var callers []*caller
	for _, name := range []string{"Alpha", "Beta", "Gamma", "Delta", "Epsilon"} {
		callers = append(callers, e.caller(name))
	}
	for _, kind := range storageKinds {
		for _, name := range []string{"one", "two"} {
			var won atomic.Int32
			var wg sync.WaitGroup
			for _, c := range callers {
				wg.Go(func() {
					r, err := c.try("POST", "/v2/"+kind+"s?name="+name, "")
					if err != nil {
						t.Error(err)
					}
					read, err := c.try("GET", "/v2/"+kind+"s/shared~"+name, "")
					if err != nil {
						t.Error(err)
					}
					switch {
					case r.status == 201 && read.status == 200:
						won.Add(1)
					case r.status != 409 || read.status != 404:
						t.Errorf("create %d, read %d", r.status, read.status)
					}
				})
			}
			wg.Wait()
			if won.Load() != 1 {
				t.Errorf("%s %s has %d owners", kind, name, won.Load())
			}
		}
	}
}

// The create request can still take effect, so another account must not take
// what it makes for its own.
func TestLostCreateClosesTheNameToOthers(t *testing.T) {
	for name, c := range map[string]struct {
		answer func(w http.ResponseWriter)
		want   int
		lost   bool
	}{
		"500":             {func(w http.ResponseWriter) { fakeapify.Fail(w, 500, "internal-error") }, 500, true},
		"408":             {func(w http.ResponseWriter) { fakeapify.Fail(w, 408, "timeout") }, 408, true},
		"connection lost": {func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, 502, true},
		"unreadable":      {func(w http.ResponseWriter) { w.WriteHeader(201) }, 409, true},
		"400":             {func(w http.ResponseWriter) { fakeapify.Fail(w, 400, "invalid-value") }, 400, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, b := e.caller("Alpha"), e.caller("Beta")
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == "POST" {
					c.answer(w)
					return true
				}
				return false
			}
			a.want(c.want, "POST", "/v2/datasets?name=shop", "")
			e.fake.Change(func() { e.fake.Intercept = nil })
			if !c.lost {
				b.want(201, "POST", "/v2/datasets?name=shop", "")
				return
			}
			b.want(409, "POST", "/v2/datasets?name=shop", "")
			a.want(201, "POST", "/v2/datasets?name=shop", "")
			if e.claims() != 0 {
				t.Error("a claim is left")
			}
		})
	}
}

func TestClientLeavesDuringCreate(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	ctx, leave := context.WithCancel(e.ctx)
	defer leave()
	e.fake.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == "POST" {
			leave()
			time.Sleep(200 * time.Millisecond)
		}
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/v2/datasets?name=shop", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.key)
	if resp, err := noRedirect().Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("the client did not leave")
	}
	e.fake.Change(func() { e.fake.Intercept = nil })
	a.want(201, "POST", "/v2/datasets?name=shop", "")
	a.want(200, "GET", "/v2/datasets/shared~shop", "")
}

func TestClaimOfAnotherProcess(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	e.exec("INSERT INTO storage_claims (kind, name, account_id, token, expires_at) VALUES ('dataset', 'shop', $1, 'other', now() + interval '1 minute')", b.account)
	a.want(409, "POST", "/v2/datasets?name=shop", "")
	if e.posts() != 0 {
		t.Error("created under the claim of another account")
	}
	a.want(201, "POST", "/v2/key-value-stores?name=shop", "")
	e.exec("UPDATE storage_claims SET expires_at = now() - interval '1 second'")
	// This claim is taken over while the create request is out.
	e.fake.Change(func() {
		e.fake.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == "POST" {
				if _, err := e.store.Pool.Exec(e.ctx, "UPDATE storage_claims SET token = 'later', account_id = $1", b.account); err != nil {
					t.Error(err)
				}
			}
			return false
		}
	})
	a.want(409, "POST", "/v2/datasets?name=shop", "")
	a.want(404, "GET", "/v2/datasets/shared~shop", "")
	if e.claims() != 1 {
		t.Error("released the claim of another request")
	}
}

func TestUnusualNames(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	for _, name := range []string{"a b", "a+b", "a/b", `a\b`, "a~b", "a%2Fb", "é", "a?b#c", "..", " "} {
		id := e.fake.AddStorage("dataset", name, time.Now())
		if r := a.want(409, "POST", "/v2/datasets?name="+url.QueryEscape(name), ""); strings.Contains(r.body, id) {
			t.Errorf("%s", r.body)
		}
	}
	for _, query := range []string{"name=x&name=y", "name=&name=y", "name=%00", "name=%ff", "name=" + strings.Repeat("x", 3000)} {
		a.want(409, "POST", "/v2/datasets?"+query, "")
	}
	if e.posts() != 0 {
		t.Errorf("%d creates", e.posts())
	}
	a.want(201, "POST", "/v2/datasets?name=Case", "")
	a.want(201, "POST", "/v2/datasets?n%61me=case", "")
}

func TestUnnamedCreates(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	for _, path := range []string{"/v2/datasets", "/v2/datasets?name="} {
		id := a.want(201, "POST", path, "").id(t)
		a.want(200, "GET", "/v2/datasets/"+id, "")
	}
	for _, r := range e.fake.Requests() {
		if strings.Contains(r.Path, "~") || r.Path == "/v2/users/me" {
			t.Errorf("looked up: %+v", r)
		}
	}
	// A name that was not in the query was not looked up.
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == "POST" {
				answerStorage(w, 201, "stOther", "shop", stamp(time.Now()))
			}
			return r.Method == "POST"
		}
	})
	a.want(409, "POST", "/v2/datasets", `{"name":"shop"}`)
	a.want(404, "GET", "/v2/datasets/stOther", "")
}

func TestNoCreateWhenTheDatabaseFails(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	e.exec("ALTER TABLE storage_claims RENAME TO gone")
	a.want(503, "POST", "/v2/datasets?name=shop", "")
	if e.posts() != 0 {
		t.Error("created without a claim")
	}
}
