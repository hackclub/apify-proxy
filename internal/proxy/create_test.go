package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

var storageKinds = []string{"dataset", "key-value-store", "request-queue"}

// answerStorage imitates the answer to a create request.
func answerStorage(w http.ResponseWriter, status int, id, name, created string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"data":{"id":%q,"name":%q,"createdAt":%s}}`, id, name, created)
}

func stamp(t time.Time) string { return t.UTC().Format(`"2006-01-02T15:04:05.000Z"`) }

// refused checks that the caller neither gets nor can read the storage.
func (c *caller) refused(kind, name, id string) {
	c.env.t.Helper()
	r := c.want(409, "POST", "/v2/"+kind+"s?name="+name, "")
	if !strings.Contains(r.body, "storage-name-not-available") || strings.Contains(r.body, id) {
		c.env.t.Errorf("%s", r.body)
	}
	c.unreadable(kind, name, id)
}

func (c *caller) unreadable(kind, name, id string) {
	c.env.t.Helper()
	for _, ident := range []string{id, "shared~" + name} {
		c.want(404, "GET", "/v2/"+kind+"s/"+ident, "")
	}
	if items := c.want(200, "GET", "/v2/"+kind+"s?unnamed=1", "").items(c.env.t); len(items) != 0 {
		c.env.t.Errorf("listed: %v", items)
	}
}

func TestRecentStorageOfSomebodyElseIsRefused(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	for _, kind := range storageKinds {
		id := e.fake.AddStorage(kind, "shop", time.Now().Add(-5*time.Second))
		a.refused(kind, "shop", id)
		a.refused(kind, "shop", id)
	}
}

// Both accounts ask before the storage exists. Upstream gives it to both, and
// the one that did not create it gets its answer first.
func TestTwoAccountsCreateTheSameNameAtOnce(t *testing.T) {
	for _, kind := range storageKinds {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			callers := map[string]*caller{"alpha": e.caller("Alpha"), "beta": e.caller("Beta")}
			var mu sync.Mutex
			var creator, id, created string
			second := make(chan struct{})
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "shared~shop") {
					time.Sleep(100 * time.Millisecond) // lets the other one look too
				}
				if r.Method != "POST" {
					return false
				}
				mu.Lock()
				first := creator == ""
				if first {
					creator = r.UserAgent()
					now := time.Now()
					created, id = stamp(now), e.fake.AddStorage(kind, "shop", now)
				}
				mu.Unlock()
				if first {
					select {
					case <-second:
						time.Sleep(100 * time.Millisecond)
					case <-time.After(300 * time.Millisecond):
					}
				} else {
					defer close(second)
				}
				answerStorage(w, 201, id, "shop", created)
				return true
			}
			replies := map[string]reply{}
			var wg sync.WaitGroup
			for name, c := range callers {
				wg.Go(func() {
					r, err := c.try("POST", "/v2/"+kind+"s?name=shop", "", "User-Agent", name)
					if err != nil {
						t.Error(err)
					}
					mu.Lock()
					replies[name] = r
					mu.Unlock()
				})
			}
			wg.Wait()
			for name, c := range callers {
				if name == creator {
					if replies[name].status != 201 {
						t.Errorf("the creator got %d %s", replies[name].status, replies[name].body)
					}
					c.want(200, "GET", "/v2/"+kind+"s/"+id, "")
					continue
				}
				if replies[name].status != 409 {
					t.Errorf("the other account got %d %s", replies[name].status, replies[name].body)
				}
				c.unreadable(kind, "shop", id)
			}
		})
	}
}
