package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/tenant"
)

func TestAuthentication(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	a.want(200, "GET", "/v2/users/me", "")
	a.want(200, "GET", "/v2/users/me?token="+a.key, "", "Authorization", "")
	for _, h := range []string{"Bearer wrong", "Bearer ", "Basic " + a.key} {
		if r := a.do("GET", "/v2/users/me?token="+a.key, "", "Authorization", h); h != "Bearer " && r.status != 401 {
			t.Errorf("Authorization %q = %d", h, r.status)
		}
	}
	if r := a.want(401, "GET", "/v2/store", "", "Authorization", "Bearer wrong"); !strings.Contains(r.body, `"error"`) {
		t.Errorf("not an Apify-shaped error: %s", r.body)
	}
	if err := e.store.RevokeAPIKey(e.ctx, a.keyID); err != nil {
		t.Fatal(err)
	}
	a.want(401, "GET", "/v2/users/me", "")
	if n := len(e.fake.Requests()); n != 0 {
		t.Errorf("%d unauthenticated requests reached upstream", n)
	}
	if strings.Contains(e.logs.String(), a.key) {
		t.Error("API key in the logs")
	}
}

func TestUsersMeIsSynthetic(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	r := a.want(200, "GET", "/v2/users/me", "")
	if r.id(t) != a.account || r.data(t)["username"] == "" {
		t.Errorf("%s", r.body)
	}
	for _, bad := range []string{"proxy-password-example", "shared@example.com", "sharedUser"} {
		if strings.Contains(r.body, bad) {
			t.Errorf("leaks %s", bad)
		}
	}
	if len(e.fake.Requests()) != 0 {
		t.Error("the upstream account was read")
	}
}

func TestDeniedRoutesNeverReachUpstream(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	for _, c := range [][2]string{
		{"GET", "/v2/users/me/limits"}, {"PUT", "/v2/users/me/limits"}, {"GET", "/v2/users/me/usage/monthly"}, {"GET", "/v2/browser-info"},
		{"POST", "/v2/webhooks"}, {"POST", "/v2/schedules"}, {"POST", "/v2/actors"}, {"PUT", "/v2/actor-tasks/task1"}, {"DELETE", "/v2/actors/actPublic1"},
		{"POST", "/v2/actor-runs/x/charge"}, {"GET", "/v2/nope"}, {"GET", "/v2//actor-runs"}, {"GET", "/v2/datasets/%2e%2e/users/me"},
	} {
		if r := a.do(c[0], c[1], ""); r.status != http.StatusForbidden && r.status != http.StatusNotFound {
			t.Errorf("%s %s = %d", c[0], c[1], r.status)
		}
	}
	a.want(400, "GET", "/v2/actor-runs?method=DELETE", "")
	a.want(400, "GET", "/v2/actors/actPublic1/runs?m%65thod=POST", "")
	if n := len(e.fake.Requests()); n != 0 {
		t.Errorf("%d denied requests reached upstream: %v", n, e.fake.Requests())
	}
}

func TestTenantsCannotReachEachOther(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	run := a.adopt(e.fake.Start("actPublic1", "", "0.02"))
	paths := [][2]string{
		{"GET", "/v2/actor-runs/" + run.ID}, {"GET", "/v2/actors/actPublic1/runs/" + run.ID}, {"PUT", "/v2/actor-runs/" + run.ID},
		{"DELETE", "/v2/actor-runs/" + run.ID}, {"POST", "/v2/actor-runs/" + run.ID + "/abort"}, {"POST", "/v2/actor-runs/" + run.ID + "/reboot"},
		{"POST", "/v2/actor-runs/" + run.ID + "/resurrect"}, {"POST", "/v2/actor-runs/" + run.ID + "/metamorph?targetActorId=actPublic2"},
		{"GET", "/v2/actor-runs/" + run.ID + "/log"}, {"GET", "/v2/logs/" + run.ID},
		{"GET", "/v2/actor-runs/" + run.ID + "/dataset/items"}, {"GET", "/v2/actors/actPublic1/runs/last"}, {"GET", "/v2/actors/actPublic1/runs/last/dataset/items"},
		{"GET", "/v2/datasets/" + run.Dataset}, {"GET", "/v2/datasets/" + run.Dataset + "/items"}, {"POST", "/v2/datasets/" + run.Dataset + "/items"}, {"DELETE", "/v2/datasets/" + run.Dataset},
		{"GET", "/v2/key-value-stores/" + run.Store + "/records/INPUT"}, {"PUT", "/v2/key-value-stores/" + run.Store + "/records/x"},
		{"GET", "/v2/request-queues/" + run.Queue + "/head"}, {"POST", "/v2/request-queues/" + run.Queue + "/requests"},
	}
	before := len(e.fake.Requests())
	for _, p := range paths {
		if r := b.do(p[0], p[1], "{}"); r.status != http.StatusNotFound {
			t.Errorf("%s %s by another tenant = %d %s", p[0], p[1], r.status, r.body)
		}
	}
	for _, q := range e.fake.Requests()[before:] {
		if strings.Contains(q.Path, run.ID) || strings.Contains(q.Path, run.Dataset) {
			t.Errorf("reached upstream: %+v", q)
		}
	}
	a.want(200, "GET", "/v2/actor-runs/"+run.ID, "")
	a.want(200, "GET", "/v2/actors/example~scraper/runs/last", "")
	if r := a.want(200, "GET", "/v2/acts/example~scraper/runs/last/dataset/items?status=SUCCEEDED&limit=5", ""); !strings.Contains(r.body, "Example") {
		t.Errorf("%s", r.body)
	}
	a.want(404, "GET", "/v2/acts/example~scraper/runs/last?status=FAILED", "")
	a.want(200, "GET", "/v2/key-value-stores/"+run.Store+"/records/INPUT", "")
	// A run that nobody owns in the database is invisible to everyone.
	a.want(404, "GET", "/v2/actor-runs/"+e.fake.Start("actPublic1", "", "1"), "")
}

func TestListsShowOnlyOwnThings(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	first := a.adopt(e.fake.Start("actPublic1", "", "0.02"))
	time.Sleep(2 * time.Millisecond)
	second := a.adopt(e.fake.Start("actPublic2", "", "0.02"))
	b.adopt(e.fake.Start("actPublic1", "", "0.03"))
	e.fake.Start("actPublic1", "", "0.04")

	r := a.want(200, "GET", "/v2/actor-runs?desc=1", "")
	if items := r.items(t); len(items) != 2 || items[0]["id"] != second.ID || items[1]["id"] != first.ID || r.data(t)["total"] != 2.0 {
		t.Errorf("%s", r.body)
	}
	if items := a.want(200, "GET", "/v2/actor-runs?offset=1&limit=1", "").items(t); len(items) != 1 || items[0]["id"] != second.ID {
		t.Errorf("%v", items)
	}
	if items := a.want(200, "GET", "/v2/actors/example~scraper/runs", "").items(t); len(items) != 1 || items[0]["id"] != first.ID {
		t.Errorf("%v", items)
	}
	if items := a.want(200, "GET", "/v2/actor-runs?status=FAILED", "").items(t); len(items) != 0 {
		t.Errorf("%v", items)
	}
	a.want(400, "GET", "/v2/actor-runs?limit=-1", "")
	a.want(400, "GET", "/v2/actor-runs?startedAfter=yesterday", "")
	if items := b.want(200, "GET", "/v2/actors", "").items(t); len(items) != 1 || items[0]["id"] != "actPublic1" {
		t.Errorf("%v", items)
	}
	if items := a.want(200, "GET", "/v2/datasets?unnamed=1", "").items(t); len(items) != 2 {
		t.Errorf("%v", items)
	}
	if items := a.want(200, "GET", "/v2/datasets", "").items(t); len(items) != 0 {
		t.Errorf("unnamed datasets listed: %v", items)
	}
}

func TestNamedStorages(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	id := a.want(201, "POST", "/v2/datasets?name=shop", "").id(t)
	if again := a.want(201, "POST", "/v2/datasets?name=shop", "").id(t); again != id {
		t.Errorf("get-or-create returned %s, want %s", again, id)
	}
	// Names are shared upstream, so this returns Alpha's dataset there.
	if r := b.do("POST", "/v2/datasets?name=shop", ""); r.status != http.StatusConflict || strings.Contains(r.body, id) {
		t.Errorf("another tenant's storage: %d %s", r.status, r.body)
	}
	a.want(200, "GET", "/v2/datasets/shared~shop/items", "")
	b.want(404, "GET", "/v2/datasets/shared~shop/items", "")
	a.want(200, "PUT", "/v2/datasets/"+id, `{"name":"renamed"}`)
	a.want(404, "GET", "/v2/datasets/shared~shop", "")
	a.want(200, "GET", "/v2/datasets/shared~renamed", "")
	if items := a.want(200, "GET", "/v2/datasets", "").items(t); len(items) != 1 || items[0]["name"] != "renamed" {
		t.Errorf("%v", items)
	}
	a.want(204, "DELETE", "/v2/datasets/"+id, "")
	a.want(404, "GET", "/v2/datasets/"+id, "")

	// A storage that predates the proxy belongs to the shared account.
	e.fake.AddStorage("key-value-store", "legacy", time.Now().Add(-time.Hour))
	a.want(409, "POST", "/v2/key-value-stores?name=legacy", "")
	a.want(404, "GET", "/v2/key-value-stores/shared~legacy/keys", "")
}

func TestPrivateActorsAndTasksNeedAGrant(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	a.want(200, "GET", "/v2/actors/example~scraper", "")
	a.want(404, "GET", "/v2/actors/shared~private", "")
	a.want(404, "GET", "/v2/actors/missing", "")
	a.want(404, "GET", "/v2/actor-tasks/task1", "")
	if items := a.want(200, "GET", "/v2/actor-tasks", "").items(t); len(items) != 0 {
		t.Errorf("%v", items)
	}
	for kind, id := range map[string]string{tenant.GrantActor: "actPrivate1", tenant.GrantTask: "task1"} {
		if err := tenant.Grant(e.ctx, e.store.Pool, a.account, kind, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	a.want(200, "GET", "/v2/actors/shared~private", "")
	a.want(200, "GET", "/v2/actor-tasks/shared~saved", "")
	if items := a.want(200, "GET", "/v2/actor-tasks", "").items(t); len(items) != 1 {
		t.Errorf("%v", items)
	}
}

func TestReadGrants(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	run := a.adopt(e.fake.Start("actPublic1", "", "0.02"))
	soon := time.Now().Add(time.Hour)
	for kind, id := range map[string]string{"run": run.ID, "dataset": run.Dataset, "key-value-store": run.Store} {
		if err := tenant.Grant(e.ctx, e.store.Pool, b.account, kind, id, &soon); err != nil {
			t.Fatal(err)
		}
	}
	r := b.want(200, "GET", "/v2/actor-runs/"+run.ID, "")
	for _, private := range []string{"192.0.2.10", "container.example.com", "ACTOR_COMPUTE_UNITS"} {
		if strings.Contains(r.body, private) {
			t.Errorf("a grant reveals %s", private)
		}
	}
	if r.data(t)["usageTotalUsd"] != 0.0 {
		t.Errorf("the reader paid nothing, but sees %v", r.data(t)["usageTotalUsd"])
	}
	if r := b.want(200, "GET", "/v2/datasets/"+run.Dataset, ""); strings.Contains(r.body, "signing-secret-example") {
		t.Error("a grant reveals the signing key")
	}
	b.want(200, "GET", "/v2/actor-runs/"+run.ID+"/dataset/items", "")
	for _, p := range [][2]string{
		{"POST", "/v2/actor-runs/" + run.ID + "/abort"}, {"DELETE", "/v2/actor-runs/" + run.ID}, {"POST", "/v2/datasets/" + run.Dataset + "/items"},
		{"DELETE", "/v2/datasets/" + run.Dataset}, {"PUT", "/v2/key-value-stores/" + run.Store + "/records/x"},
	} {
		b.want(403, p[0], p[1], "{}")
	}
	if items := b.want(200, "GET", "/v2/actor-runs", "").items(t); len(items) != 0 {
		t.Errorf("granted runs are not the caller's own: %v", items)
	}
	b.want(404, "GET", "/v2/actor-runs/"+run.ID+"/request-queue", "")
	if _, err := e.store.Pool.Exec(e.ctx, "UPDATE resource_grants SET expires_at = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	b.want(404, "GET", "/v2/actor-runs/"+run.ID, "")
	b.want(404, "GET", "/v2/datasets/"+run.Dataset+"/items", "")
}

func TestSuspendedAccountsCannotWrite(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	run := a.adopt(e.fake.Start("actPublic1", "", "0.02"))
	if err := e.store.SuspendAccount(e.ctx, a.account, "manual"); err != nil {
		t.Fatal(err)
	}
	a.want(200, "GET", "/v2/datasets/"+run.Dataset+"/items", "")
	a.want(402, "POST", "/v2/datasets", "")
	a.want(402, "POST", "/v2/datasets/"+run.Dataset+"/items", "[]")
	if err := e.store.ResumeAccount(e.ctx, a.account); err != nil {
		t.Fatal(err)
	}
	a.want(201, "POST", "/v2/datasets", "")
}

func TestDatabaseFailureDeniesAccess(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	run := a.adopt(e.fake.Start("actPublic1", "", "0.02"))
	if _, err := e.store.Pool.Exec(e.ctx, "ALTER TABLE resources RENAME TO resources_gone"); err != nil {
		t.Fatal(err)
	}
	before := len(e.fake.Requests())
	a.want(503, "GET", "/v2/datasets/"+run.Dataset+"/items", "")
	e.store.Close()
	if r := a.do("GET", "/v2/store", ""); r.status != 503 {
		t.Errorf("%d", r.status)
	}
	if len(e.fake.Requests()) != before {
		t.Error("forwarded without an access decision")
	}
}

func TestPreflight(t *testing.T) {
	e := newEnv(t)
	a := e.caller("Alpha")
	r := a.want(204, "OPTIONS", "/v2/actor-runs", "", "Authorization", "")
	if r.header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(r.header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("%v", r.header)
	}
}
