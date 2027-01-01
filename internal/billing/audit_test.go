package billing

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

func TestMalformedLedgerIsNoEvidence(t *testing.T) {
	for name, body := range map[string]string{
		"no data":      `{"has_more":false}`,
		"null data":    `{"has_more":false,"data":null}`,
		"wrong total":  `{"has_more":false,"total_count":3,"data":[]}`,
		"empty object": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.ready(5_000_000)
			e.fake.Change(func() { e.fake.AfterTransfer = lost("dropped") })
			e.sweep()
			e.age(5 * time.Hour)
			e.fake.Change(func() {
				e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
					if strings.HasSuffix(r.URL.Path, "/transactions") {
						_, _ = w.Write([]byte(body))
						return true
					}
					return false
				}
			})
			if err := e.Reconcile(e.ctx); err == nil {
				t.Error("accepted as a complete ledger")
			}
			e.wantState(StateUnknown + "!")
			e.sweep()
			if e.fake.Posts() != 1 {
				t.Error("paid twice")
			}
		})
	}
}

func TestRefreshOutageIsNotAnUnknownTransfer(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.ExpireAccess()
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/oauth/token") {
				fakehcb.Fail(w, 503, "service_unavailable")
				return true
			}
			return false
		}
	})
	e.sweep()
	e.wantState(StateFailed)
	e.onTransfer(nil)
	e.age(time.Hour)
	e.sweep()
	e.wantBalance(a, 0)
}

func TestParentIsNeverBilledToItself(t *testing.T) {
	e := newEnv(t)
	e.account("Parent", "org_parent", 5_000_000)
	e.must(e.link(PurposeService, "", "service"))
	e.sweep()
	if e.fake.Posts() != 0 {
		t.Error("the parent organization pays itself")
	}
}
