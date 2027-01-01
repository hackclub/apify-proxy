package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

const (
	target2 = "/v2/actors/actPublic2"
	limited = `,"actorPermissionLevel":"LIMITED_PERMISSIONS"`
	full    = `,"actorPermissionLevel":"FULL_PERMISSIONS"`
)

// describe makes Apify answer with these attributes of actPublic2 from now on.
func (e *env) describe(attributes string) {
	e.answerTarget(200, `{"data":{"id":"actPublic2","name":"crawler","username":"example","isPublic":true`+attributes+`}}`)
}

// answerTarget makes Apify answer lookups of actPublic2 like this from now on.
func (e *env) answerTarget(status int, body string) {
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet || (r.URL.Path != target2 && r.URL.Path != "/v2/actors/example~crawler") {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return true
		}
	})
}

// finishedRun starts a run that has ended, and returns its metamorph path.
func (c *caller) finishedRun() (id, metamorph string) {
	c.env.t.Helper()
	id = c.want(201, "POST", runs1+"?waitForFinish=5", "{}").id(c.env.t)
	return id, "/v2/actor-runs/" + id + "/metamorph?targetActorId=actPublic2"
}

// metamorphs returns the metamorph requests that reached Apify.
func (e *env) metamorphs() (out []fakeapify.Request) {
	for _, r := range e.fake.Requests() {
		if strings.HasSuffix(r.Path, "/metamorph") {
			out = append(out, r)
		}
	}
	return out
}

// row returns everything that is recorded about a run.
func (e *env) row(id string) (row string) {
	e.t.Helper()
	if err := e.store.Pool.QueryRow(e.ctx, "SELECT to_jsonb(runs)::text FROM runs WHERE apify_run_id = $1", id).Scan(&row); err != nil {
		e.t.Fatal(err)
	}
	return row
}

// wantUntouched checks that a refused change left no trace: nothing was sent,
// and the run neither counts as open nor reserves more than before.
func (e *env) wantUntouched(id, before string) {
	e.t.Helper()
	if got := e.metamorphs(); len(got) != 0 {
		e.t.Errorf("sent to Apify: %v", got)
	}
	if after := e.row(id); after != before {
		e.t.Errorf("the run changed from\n%s to\n%s", before, after)
	}
}

var notLimited = map[string]string{
	"full":        full,
	"missing":     "",
	"null":        `,"actorPermissionLevel":null`,
	"empty":       `,"actorPermissionLevel":""`,
	"new":         `,"actorPermissionLevel":"EXAMPLE_PERMISSIONS"`,
	"lower case":  `,"actorPermissionLevel":"limited_permissions"`,
	"with spaces": `,"actorPermissionLevel":" LIMITED_PERMISSIONS "`,
}

func TestMetamorphNeedsLimitedPermissions(t *testing.T) {
	for name, attributes := range notLimited {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			id, path := a.finishedRun()
			before := e.row(id)
			e.describe(attributes)
			for range 2 {
				if r := a.want(403, "POST", path, ""); !strings.Contains(r.body, "full-permission-actor-not-allowed") {
					t.Errorf("%s", r.body)
				}
			}
			a.want(403, "POST", "/v2/acts/actPublic1/runs/last/metamorph?targetActorId=example~crawler", "")
			e.wantUntouched(id, before)
		})
	}
}

func TestMetamorphReadsTheLevelFresh(t *testing.T) {
	for name, attributes := range notLimited {
		t.Run("limited to "+name, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			id, path := a.finishedRun()
			before := e.row(id)
			e.describe(limited)
			a.want(200, "GET", target2, "") // remembers the Actor
			e.describe(attributes)
			a.want(403, "POST", path, "")
			e.wantUntouched(id, before)
		})
	}
	t.Run("full to limited", func(t *testing.T) {
		e := newEnv(t)
		a := e.caller("Alpha")
		_, path := a.finishedRun()
		e.describe(full)
		a.want(200, "GET", target2, "")
		a.want(403, "POST", path, "")
		e.describe(limited)
		a.want(200, "POST", path, "")
		e.describe(full)
		a.want(403, "POST", path, "")
		if got := e.metamorphs(); len(got) != 1 || got[0].Query != "targetActorId=actPublic2" {
			t.Errorf("%v", got)
		}
	})
	t.Run("public to private", func(t *testing.T) {
		e := newEnv(t)
		a := e.caller("Alpha")
		id, path := a.finishedRun()
		before := e.row(id)
		a.want(200, "GET", target2, "")
		e.describe(`,"isPublic":false` + limited)
		a.want(404, "POST", path, "")
		e.wantUntouched(id, before)
	})
}

// What the proxy remembers must not stand in for an answer that it did not get.
func TestMetamorphWithoutAnAnswer(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		body   string
		want   int
	}{
		"gone":         {404, `{"error":{"type":"record-not-found","message":"example"}}`, 404},
		"failure":      {500, `{"error":{"type":"internal","message":"example"}}`, 500},
		"rate limit":   {429, `{"error":{"type":"rate-limit-exceeded","message":"example"}}`, 429},
		"cut off":      {200, `{"data":{"id":"actPublic2"`, 503},
		"no data":      {200, `{"data":null}`, 503},
		"no ID":        {200, `{"data":{"isPublic":true` + limited + `}}`, 503},
		"not a string": {200, `{"data":{"id":"actPublic2","isPublic":true,"actorPermissionLevel":["LIMITED_PERMISSIONS"]}}`, 503},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			id, path := a.finishedRun()
			before := e.row(id)
			a.want(200, "GET", target2, "")
			e.answerTarget(answer.status, answer.body)
			a.want(answer.want, "POST", path, "")
			e.wantUntouched(id, before)
		})
	}
	t.Run("lost connection", func(t *testing.T) {
		e := newEnv(t)
		a := e.caller("Alpha")
		id, path := a.finishedRun()
		before := e.row(id)
		a.want(200, "GET", target2, "")
		e.fake.Change(func() {
			e.fake.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == target2 {
					panic(http.ErrAbortHandler)
				}
				return false
			}
		})
		a.want(502, "POST", path, "")
		e.wantUntouched(id, before)
	})
}

// readerFunc runs when the proxy reads the body of a request.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

// A client decides how long its body takes, so the level is read after it.
func TestMetamorphReadsTheLevelAfterTheBody(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	id, path := a.finishedRun()
	before := e.row(id)
	e.describe(limited)
	r := httptest.NewRequest("POST", path, readerFunc(func([]byte) (int, error) {
		e.describe(full)
		return 0, io.EOF
	}))
	r.Header.Set("Authorization", "Bearer "+a.key)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("%d %s, want 403", w.Code, w.Body)
	}
	e.wantUntouched(id, before)
}

func TestRefusedMetamorphKeepsSharedAccess(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	id := a.wantCache("MISS", runs1, "{}").id(t)
	b.wantCache("HIT", runs1, "{}")
	e.describe("")
	a.want(403, "POST", "/v2/actor-runs/"+id+"/metamorph?targetActorId=actPublic2", "")
	b.wantAll(200, shared(e.upstream(0)))
}

func TestMetamorphWithFullPermissionsAllowed(t *testing.T) {
	for name, attributes := range notLimited {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(o *Options) { o.AllowFullPermissionActors = true })
			a := e.caller("Alpha")
			_, path := a.finishedRun()
			e.describe(attributes)
			a.want(200, "POST", path, "")
			// The level does not matter, so neither does a failed lookup of it.
			e.answerTarget(500, "{}")
			a.want(200, "POST", path, "")
			a.want(404, "POST", strings.Replace(path, "actPublic2", "actPrivate1", 1), "")
		})
	}
}

// Only a change into another Actor asks for the level of one.
func TestOtherRestartsDoNotReadTheLevel(t *testing.T) {
	for _, op := range []string{"reboot", "resurrect"} {
		t.Run(op, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			id, _ := a.finishedRun()
			before := len(e.fake.Requests())
			a.want(200, "POST", fmt.Sprintf("/v2/actor-runs/%s/%s", id, op), "")
			for _, r := range e.fake.Requests()[before:] {
				if strings.HasPrefix(r.Path, "/v2/actors/") {
					t.Errorf("asked for %s", r.Path)
				}
			}
		})
	}
}
