package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

func (e *env) runState(apifyID string) (state, status string) {
	e.t.Helper()
	if err := e.store.Pool.QueryRow(e.ctx, "SELECT state, apify_status FROM runs WHERE apify_run_id = $1", apifyID).Scan(&state, &status); err != nil {
		e.t.Fatal(err)
	}
	return
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.Pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// upstream returns the nth run that reached the fake.
func (e *env) upstream(n int) fakeapify.Run {
	e.t.Helper()
	all := e.fake.Runs()
	if n >= len(all) {
		e.t.Fatalf("only %d runs reached upstream", len(all))
	}
	return all[n]
}

// eventually polls until ok returns true.
func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	e.t.Fatalf("timed out waiting for %s", what)
}

func TestAsyncRunBelongsToItsCaller(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	for _, prefix := range []string{"/v2/acts/example~scraper", "/v2/actors/actPublic2"} {
		r := a.want(201, "POST", prefix+"/runs?memory=512&token="+a.key, `{"q":"private-input-example"}`)
		id := r.id(t)
		a.want(200, "GET", "/v2/actor-runs/"+id, "")
		b.want(404, "GET", "/v2/actor-runs/"+id, "")
		if r := a.want(200, "GET", "/v2/datasets/"+r.data(t)["defaultDatasetId"].(string)+"/items", ""); !strings.Contains(r.body, "Example") {
			t.Errorf("%s", r.body)
		}
		if state, status := e.runState(id); state != "finished" || status != "SUCCEEDED" {
			t.Errorf("state %s %s", state, status)
		}
	}
	up := e.fake.Runs()
	if len(up) != 2 {
		t.Fatalf("upstream got %+v", up)
	}
	if string(up[0].Body) != `{"q":"private-input-example"}` || !strings.Contains(up[0].Query, "memory=512") || strings.Contains(up[0].Query, "token") {
		t.Errorf("upstream got %+v", up)
	}
	if !strings.Contains(up[0].Query, "forcePermissionLevel=LIMITED_PERMISSIONS") {
		t.Error("the run could read the whole shared account")
	}
	if n := e.count(`SELECT count(*) FROM runs WHERE runs::text LIKE '%private-input-example%'`); n != 0 {
		t.Error("raw input stored in the database")
	}
	if strings.Contains(e.logs.String(), "private-input-example") {
		t.Error("raw input in the logs")
	}
}

// Clients wait for runs by polling lists, so these cannot lag behind.
func TestListsShowTheCurrentStatus(t *testing.T) {
	e := newEnv(t)
	e.finishesAfter(-1)
	a := e.caller("Alpha")
	id := a.want(201, "POST", "/v2/acts/actPublic1/runs", "{}").id(t)
	e.fake.Finish(id, "SUCCEEDED", "0.01")
	if items := a.want(200, "GET", "/v2/actor-runs?status=SUCCEEDED", "").items(t); len(items) != 1 {
		t.Errorf("%v", items)
	}
	id = a.want(201, "POST", "/v2/acts/actPublic2/runs", "{}").id(t)
	e.fake.Finish(id, "SUCCEEDED", "0.01")
	a.want(200, "GET", "/v2/acts/actPublic2/runs/last?status=SUCCEEDED", "")
}

func TestStartIgnoresUnusedRunOptions(t *testing.T) {
	e := newEnv(t)
	e.fake.AfterStart = func(w http.ResponseWriter, run *fakeapify.Run) bool {
		data := run.JSON()
		data["options"] = map[string]any{"maxTotalChargeUsd": "default"}
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]any{"data": data}); err != nil {
			t.Error(err)
		}
		return true
	}
	id := e.caller("Alpha").want(201, "POST", runs1, "{}").id(t)
	if state, status := e.runState(id); state != "running" || status != "RUNNING" {
		t.Errorf("run state = %s %s, want running RUNNING", state, status)
	}
}

func TestWaitForFinish(t *testing.T) {
	e := newEnv(t)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: 50 * time.Millisecond} }
	a := e.caller("Alpha")
	if r := a.want(201, "POST", "/v2/acts/actPublic1/runs", "{}"); r.data(t)["status"] != "RUNNING" {
		t.Errorf("%s", r.body)
	}
	if r := a.want(201, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", `{"n":2}`); r.data(t)["status"] != "SUCCEEDED" {
		t.Errorf("%s", r.body)
	}
}

func TestSyncItems(t *testing.T) {
	e := newEnv(t)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome {
		return fakeapify.Outcome{Delay: 30 * time.Millisecond, Items: `[{"n":1},{"n":2},{"n":3}]`}
	}
	a := e.caller("Alpha")
	r := a.want(201, "POST", "/v2/acts/example~scraper/run-sync-get-dataset-items?limit=2&timeout=60", `{"q":1}`)
	if r.body != "[{\"n\":1},{\"n\":2}]\n" || r.header.Get("X-Apify-Pagination-Count") != "2" || !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") {
		t.Errorf("%q %v", r.body, r.header)
	}
	r = a.want(201, "GET", "/v2/acts/example~scraper/run-sync-get-dataset-items?format=csv", "")
	if r.body != "title\nExample\n" || !strings.HasPrefix(r.header.Get("Content-Type"), "text/csv") {
		t.Errorf("%q %v", r.body, r.header)
	}
	for _, q := range e.fake.Requests() {
		if strings.Contains(q.Path, "run-sync") {
			t.Error("a sync start was forwarded, so its run ID would be unknown")
		}
		if strings.HasSuffix(q.Path, "/items") && strings.Contains(q.Query, "timeout") {
			t.Errorf("run options sent to the dataset: %s", q.Query)
		}
	}
	if n := e.count("SELECT count(*) FROM runs WHERE account_id = $1 AND state = 'finished'", a.account); n != 2 {
		t.Errorf("%d finished runs recorded", n)
	}
}

func TestSyncOutput(t *testing.T) {
	e := newEnv(t)
	e.fake.Plan = func(_ string, body []byte) fakeapify.Outcome {
		if string(body) == "{}" {
			return fakeapify.Outcome{}
		}
		return fakeapify.Outcome{Output: `{"answer":42}`}
	}
	a := e.caller("Alpha")
	if r := a.want(201, "POST", "/v2/acts/actPublic1/run-sync", `{"q":1}`); r.body != `{"answer":42}` {
		t.Errorf("%q", r.body)
	}
	if r := a.want(201, "POST", "/v2/acts/actPublic1/run-sync?outputRecordKey=INPUT", `{"q":1}`); r.body != `{"q":1}` {
		t.Errorf("%q", r.body)
	}
	if r := a.want(201, "POST", "/v2/acts/actPublic1/run-sync", `{}`); r.body != "" {
		t.Errorf("a run without an OUTPUT record returned %q", r.body)
	}
}

func TestSyncFailureAndTimeout(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.SyncTimeout = 150 * time.Millisecond })
	a := e.caller("Alpha")
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Status: "FAILED"} }
	r := a.want(400, "POST", "/v2/acts/actPublic1/run-sync-get-dataset-items", "{}")
	if !strings.Contains(r.body, `"type":"run-failed"`) || !strings.Contains(r.body, e.upstream(0).ID) {
		t.Errorf("%s", r.body)
	}
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	r = a.want(408, "POST", "/v2/acts/actPublic1/run-sync", `{"n":2}`)
	if !strings.Contains(r.body, `"type":"run-timeout-exceeded"`) {
		t.Errorf("%s", r.body)
	}
	id := e.upstream(1).ID
	if state, _ := e.runState(id); state != "running" {
		t.Errorf("the run was not kept: %s", state)
	}
	a.want(200, "GET", "/v2/actor-runs/"+id, "")
}

func TestSyncSurvivesPollingErrors(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	n := 0
	e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v2/actor-runs/") {
			if n++; n <= 2 {
				fakeapify.Fail(w, []int{500, 429}[n-1], "example")
				return true
			}
		}
		return false
	}
	a.want(201, "POST", "/v2/acts/actPublic1/run-sync-get-dataset-items", "{}")
}

func TestClientLeavingDuringStartKeepsTheRun(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	ctx, cancel := context.WithCancel(e.ctx)
	e.fake.AfterStart = func(http.ResponseWriter, *fakeapify.Run) bool {
		cancel()
		time.Sleep(50 * time.Millisecond)
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/v2/acts/actPublic1/runs", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.key)
	if resp, err := http.DefaultClient.Do(req); err == nil && resp != nil {
		resp.Body.Close()
	}
	e.eventually("the run to be recorded", func() bool {
		return e.count("SELECT count(*) FROM runs WHERE apify_run_id IS NOT NULL AND account_id = $1", a.account) == 1
	})
}

func TestRejectedStart(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "POST" {
			w.Header().Set("Retry-After", "7")
			fakeapify.Fail(w, 429, "rate-limit-exceeded")
			return true
		}
		return false
	}
	r := a.want(429, "POST", "/v2/acts/actPublic1/runs", "{}")
	if !strings.Contains(r.body, "rate-limit-exceeded") || r.header.Get("Retry-After") != "7" {
		t.Errorf("%s %v", r.body, r.header)
	}
	if n := e.count("SELECT count(*) FROM runs WHERE state = 'start_failed'"); n != 1 {
		t.Errorf("%d rejected starts recorded", n)
	}
}

func TestLostStartAnswerIsUncertain(t *testing.T) {
	for name, after := range map[string]func(http.ResponseWriter, *fakeapify.Run) bool{
		"server error":    func(w http.ResponseWriter, _ *fakeapify.Run) bool { fakeapify.Fail(w, 500, "internal"); return true },
		"connection lost": func(http.ResponseWriter, *fakeapify.Run) bool { panic(http.ErrAbortHandler) },
		"truncated": func(w http.ResponseWriter, _ *fakeapify.Run) bool {
			_, _ = w.Write([]byte(`{"data":{"id":"ru`))
			return true
		},
		"not a run": func(w http.ResponseWriter, _ *fakeapify.Run) bool { _, _ = w.Write([]byte(`{"data":{}}`)); return true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.caller("Alpha")
			e.fake.AfterStart = after
			if r := a.do("POST", "/v2/acts/actPublic1/runs", "{}"); r.status < 500 {
				t.Errorf("status %d", r.status)
			}
			if n := e.count("SELECT count(*) FROM runs WHERE state = 'uncertain'"); n != 1 {
				t.Errorf("%d uncertain runs; a run that may exist was treated as free", n)
			}
		})
	}
}

func TestStartAccess(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	a.want(404, "POST", "/v2/acts/shared~private/runs", "{}")
	a.want(404, "POST", "/v2/acts/missing/runs", "{}")
	a.want(404, "POST", "/v2/actor-tasks/task1/runs", "{}")
	a.want(413, "POST", "/v2/acts/actPublic1/runs", `"`+strings.Repeat("x", 1<<20)+`"`)
	if err := tenant.Grant(e.ctx, e.store.Pool, a.account, tenant.GrantTask, "task1"); err != nil {
		t.Fatal(err)
	}
	a.want(201, "POST", "/v2/actor-tasks/shared~saved/runs", "{}")
	a.want(200, "GET", "/v2/actor-tasks/task1/runs/last", "")
	if items := a.want(200, "GET", "/v2/actor-tasks/task1/runs", "").items(t); len(items) != 1 {
		t.Errorf("%v", items)
	}
	if err := e.store.SuspendAccount(e.ctx, a.account, "manual"); err != nil {
		t.Fatal(err)
	}
	a.want(402, "POST", "/v2/acts/actPublic1/runs", "{}")
	if n := len(e.fake.Runs()); n != 1 {
		t.Errorf("%d runs started", n)
	}
}

func TestReopeningARun(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	id := a.want(201, "POST", "/v2/acts/actPublic1/runs?waitForFinish=5", "{}").id(t)
	for _, op := range []string{"resurrect", "reboot", "metamorph?targetActorId=example~crawler"} {
		a.want(200, "GET", "/v2/actor-runs/"+id, "")
		a.want(200, "POST", "/v2/actor-runs/"+id+"/"+op, "")
		if state, _ := e.runState(id); state != "running" {
			t.Errorf("%s left the run %s", op, state)
		}
		e.fake.Finish(id, "SUCCEEDED", "0.05")
		a.want(200, "GET", "/v2/actor-runs/"+id, "")
		if state, _ := e.runState(id); state != "finished" {
			t.Errorf("after %s: %s", op, state)
		}
	}
	a.want(404, "POST", "/v2/actor-runs/"+id+"/metamorph?targetActorId=actPrivate1", "")
	a.want(403, "POST", "/v2/actor-runs/"+id+"/metamorph?targetActorId=actFull", "")
	a.want(400, "POST", "/v2/actor-runs/"+id+"/metamorph", "")
	a.want(200, "POST", "/v2/actor-runs/"+id+"/abort", "")
}
