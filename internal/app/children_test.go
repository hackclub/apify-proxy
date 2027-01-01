package app

import (
	"net/http"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

// The children of a $1 token cost $25. The service must not wait for the next
// reconciliation to count and stop them.
func TestChildrenOfATokenAreStoppedBeforeReconciliation(t *testing.T) {
	e := newEnv(t, "RUN_RECONCILE_INTERVAL", "15m")
	key := e.approved("org_child1", 1)
	var children []string
	e.apify.Change(func() {
		e.apify.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
		// They exist before the proxy knows the run that started them.
		e.apify.AfterStart = func(_ http.ResponseWriter, parent *fakeapify.Run) bool {
			for range 2 {
				id := e.apify.StartRunning("actPublic2", parent.ID)
				e.apify.SetCost(id, "12.5")
				children = append(children, id)
			}
			return false
		}
	})
	if r := e.proxy(key, "POST", "/v2/acts/actPublic1/runs", "{}"); r.status != 201 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	stopped := func() (n int) {
		for _, r := range e.apify.Runs() {
			if r.Parent != "" && r.Status == "ABORTED" {
				n++
			}
		}
		return n
	}
	for end := time.Now().Add(5 * time.Second); stopped() < 2 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := stopped(); n != len(children) {
		t.Errorf("%d of %d children were stopped", n, len(children))
	}
	if v := e.must(key, "get_token_status", `{}`); v["status"] != "exhausted" || v["spent_usd"] != "25" {
		t.Errorf("%v", v)
	}
}
