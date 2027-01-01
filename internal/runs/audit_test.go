package runs

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

func (e *env) intercept(f func(w http.ResponseWriter, r *http.Request) bool) {
	e.fake.Change(func() { e.fake.Intercept = f })
}

func TestMalformedListIsNoEvidence(t *testing.T) {
	for name, body := range map[string]string{
		"no items":  `{"data":{}}`,
		"null":      `{"data":{"items":null,"total":0}}`,
		"cut short": `{"data":{"items":[],"count":5,"total":5}}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.account("Alpha", 50)
			e.begin(a)
			e.age(30 * time.Minute)
			e.intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v2/actor-runs" {
					_, _ = w.Write([]byte(body))
					return true
				}
				return false
			})
			if err := e.Reconcile(e.ctx); err == nil {
				t.Error("accepted as a complete list")
			}
			if s := e.text("SELECT state FROM runs"); s != StateUncertain || e.spend(a.AccountID) == 0 {
				t.Errorf("freed without evidence: %s", s)
			}
		})
	}
}

func TestReplayedStartTokenDoesNotBlockReconciliation(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	e.start(a)
	// Someone who can read the token of their own run starts another with it.
	req, err := http.NewRequest("POST", e.fake.URL+"/v2/actors/actPublic1/runs", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fakeapify.Token)
	req.Header.Set("User-Agent", TokenMarker+e.text("SELECT start_token FROM runs"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp == nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	e.reconcile()
	if n := e.num("SELECT count(*) FROM unattributed_runs"); n != 1 {
		t.Errorf("%d unattributed", n)
	}
}

func TestOneUnreadableRunDoesNotHideOthers(t *testing.T) {
	e := newEnv(t)
	broken, fine := e.fake.Start("actPublic2", "", "0.1"), e.fake.Start("actPublic2", "", "0.2")
	e.intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, broken) {
			fakeapify.Fail(w, 500, "internal")
			return true
		}
		return false
	})
	if err := e.Reconcile(e.ctx); err == nil {
		t.Error("an unread run was forgotten")
	}
	if n := e.num("SELECT count(*) FROM unattributed_runs WHERE apify_run_id = $1", fine); n != 1 {
		t.Error("one broken run hides the others")
	}
	e.intercept(nil)
	e.reconcile()
	if n := e.num("SELECT count(*) FROM unattributed_runs"); n != 2 {
		t.Errorf("%d found after recovery", n)
	}
}

func TestChildRunsStopAtTheMonthlyLimit(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 6)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	parent := e.start(a)
	child := e.fake.StartRunning("actPublic2", parent)
	e.fake.SetCost(child, "0.9")
	e.reconcile()
	e.check()
	status := func() string {
		for _, r := range e.fake.Runs() {
			if r.ID == child {
				return r.Status
			}
		}
		return "gone"
	}
	if s := status(); s != "RUNNING" {
		t.Fatalf("aborted within the limit: %s", s)
	}
	e.fake.SetCost(child, "1.1")
	e.age(time.Minute)
	e.check()
	if s := status(); s != "ABORTED" {
		t.Errorf("a child run spends past the account's limit: %s", s)
	}
}

func TestDatabaseFailureAfterStartIsRecovered(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	p := e.begin(a)
	e.exec(`CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''disk full''; END'`)
	e.exec("CREATE TRIGGER broken BEFORE UPDATE ON runs FOR EACH ROW EXECUTE FUNCTION broken()")
	if _, _, err := e.Launch(e.ctx, p, "/v2/actors/actPublic1/runs", url.Values{}, http.Header{}, nil); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("%v", err)
	}
	e.exec("DROP TRIGGER broken ON runs")
	e.reconcile()
	e.age(48 * time.Hour)
	e.check()
	if got := e.ledger(a.AccountID); got != 10_000 {
		t.Errorf("ledger %d", got)
	}
}

func TestStaleReadDoesNotSettleAResurrectedRun(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", 50)
	id := e.start(a)
	e.age(48 * time.Hour)
	e.check()
	old, err := e.Client.Run(e.ctx, id, 0)
	old = need(t, old, err)
	if _, err := e.Resurrect(e.ctx, id, "", 5_000_000, 0); err != nil {
		t.Fatal(err)
	}
	resp, err := e.Client.Exchange(e.ctx, "POST", "/v2/actor-runs/"+id+"/resurrect", nil, nil, nil)
	if err != nil || resp == nil || resp.Status != 200 {
		t.Fatal(err)
	}
	// A read from before the resurrection is recorded after it.
	e.must(e.Observe(e.ctx, old))
	e.fake.Finish(id, "SUCCEEDED", "0.90")
	e.age(48 * time.Hour)
	e.check()
	if got := e.ledger(a.AccountID); got != 900_000 {
		t.Errorf("ledger %d; the cost after the resurrection is lost", got)
	}
}
