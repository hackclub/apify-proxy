package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/policy"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// storagePaths returns every allowed operation on storages, for this run and its
// storages, as pairs of method and path.
func storagePaths(run, dataset, kv, queue string) (reads, writes, deletes [][2]string) {
	for _, r := range policy.Routes() {
		method, path, _ := strings.Cut(r, " ")
		id := map[string]string{"/v2/datasets/": dataset, "/v2/key-value-stores/": kv, "/v2/request-queues/": queue}
		for prefix, v := range id {
			if strings.HasPrefix(path, prefix) {
				path = strings.Replace(path, "{storage}", v, 1)
			}
		}
		path = strings.NewReplacer("{actor}", "actPublic1", "{task}", "task1", "{run}", run, "{key}", "INPUT", "{request}", "request1").Replace(path)
		m, ok := policy.Classify(method, path)
		if !ok || m.Kind != policy.Storage && m.Kind != policy.StorageCreate && m.Kind != policy.StorageList {
			continue
		}
		p := [2]string{method, path}
		switch {
		case !m.Write:
			reads = append(reads, p)
		case method == http.MethodDelete:
			deletes = append(deletes, p)
		default:
			writes = append(writes, p)
		}
	}
	return reads, writes, deletes
}

// spender returns a key with its own limit and a run that cost 0.02 USD.
func (e *env) spender(limit int64) (c *caller, paths func() (reads, writes, deletes [][2]string)) {
	e.t.Helper()
	c = e.caller("Alpha").limited(limit, 0)
	run := c.adopt(e.fake.Start("actPublic1", "", "0.02"))
	e.exec("UPDATE runs SET cost_micros = 20000, task_id = 'task1'")
	if err := tenant.Grant(e.ctx, e.store.Pool, c.account, tenant.GrantTask, "task1"); err != nil {
		e.t.Fatal(err)
	}
	return c, func() ([][2]string, [][2]string, [][2]string) {
		return storagePaths(run.ID, run.Dataset, run.Store, run.Queue)
	}
}

func TestNothingLeftRefusesStorageWrites(t *testing.T) {
	for name, c := range map[string]struct{ sql, kind string }{
		"key, to the last micro": {"UPDATE api_keys SET max_spend_micros = 20000", "token-limit-reached"},
		"key, over the limit":    {"UPDATE api_keys SET max_spend_micros = 1", "token-limit-reached"},
		"key, held by a run":     {"UPDATE runs SET state = 'running', reserved_micros = 1000000, cost_micros = NULL", "token-limit-reached"},
		"month":                  {"UPDATE accounts SET spend_limit_micros = 20000", "spend-limit-reached"},
		"suspended":              {"UPDATE accounts SET status = 'suspended'", "account-suspended"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, paths := e.spender(1_000_000)
			e.exec(c.sql)
			reads, writes, deletes := paths()
			if len(writes) < 40 || len(reads) < 40 || len(deletes) < 20 {
				t.Fatalf("%d reads, %d writes, %d deletes", len(reads), len(writes), len(deletes))
			}
			before := len(e.fake.Requests())
			for _, p := range writes {
				if r := a.do(p[0], p[1], "{}"); r.status != 402 || !strings.Contains(r.body, c.kind) {
					t.Errorf("%s %s = %d %s", p[0], p[1], r.status, r.body)
				}
			}
			for _, q := range e.fake.Requests()[before:] {
				// A path below the last run looks up its Actor or task.
				if q.Method != http.MethodGet {
					t.Errorf("reached upstream: %+v", q)
				}
			}
			for _, p := range reads {
				if r := a.do(p[0], p[1], ""); r.status != 200 {
					t.Errorf("%s %s = %d %s", p[0], p[1], r.status, r.body)
				}
			}
			for _, p := range deletes {
				// Later ones find that an earlier one deleted the storage.
				if r := a.do(p[0], p[1], ""); r.status/100 != 2 && r.status != 404 {
					t.Errorf("%s %s = %d %s", p[0], p[1], r.status, r.body)
				}
			}
			if n := e.count("SELECT count(*) FROM resources"); n != 0 {
				t.Errorf("%d storages left", n)
			}
		})
	}
}

func TestSomethingLeftAllowsStorageWrites(t *testing.T) {
	for name, sql := range map[string]string{
		"one micro left": "UPDATE api_keys SET max_spend_micros = 20001",
		"no limit":       "UPDATE api_keys SET max_spend_micros = NULL",
		// The key's limit is for its whole life, and the account's for a month.
		"spent last month": "UPDATE runs SET counted_at = now() - interval '40 days'; UPDATE accounts SET spend_limit_micros = 20000",
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, paths := e.spender(1_000_000)
			e.exec(sql)
			_, writes, _ := paths()
			for _, p := range writes {
				if r := a.do(p[0], p[1], "{}"); r.status/100 != 2 {
					t.Errorf("%s %s = %d %s", p[0], p[1], r.status, r.body)
				}
			}
		})
	}
}

// Another key of the same account has a limit of its own.
func TestNothingLeftIsPerKey(t *testing.T) {
	e := newEnv(t)
	a, _ := e.spender(20_000)
	a.want(402, "POST", "/v2/datasets", "")
	a.limited(1, 0).want(201, "POST", "/v2/datasets", "")
}

func TestRefusedWriteChangesNothing(t *testing.T) {
	e := newEnv(t)
	all, b := e.caller("Alpha"), e.caller("Beta")
	a := all.limited(10_000_000, 0)
	a.wantCache("MISS", runs1, "{}")
	b.wantCache("HIT", runs1, "{}")
	run := e.upstream(0)
	e.exec("UPDATE api_keys SET max_spend_micros = 1 WHERE id = $1", a.keyID)
	a.want(402, "POST", "/v2/datasets/"+run.Dataset+"/items", "[]")
	b.wantAll(200, shared(run))
	// The name of a refused storage stays free.
	a.want(402, "POST", "/v2/datasets?name=shop", "")
	if n := e.count("SELECT count(*) FROM storage_claims"); n != 0 {
		t.Errorf("%d claims", n)
	}
	b.want(201, "POST", "/v2/datasets?name=shop", "")
	a.want(402, "POST", "/v2/datasets?name=shop", "")
	// Whoever may not write learns that first, and nobody learns more.
	a.want(404, "POST", "/v2/datasets/shared~shop/items", "[]")
	e.exec("UPDATE accounts SET spend_limit_micros = 0 WHERE id = $1", b.account)
	b.want(403, "POST", "/v2/datasets/"+run.Dataset+"/items", "[]")
}

func TestRefusedWriteIsNotRead(t *testing.T) {
	e := newEnv(t)
	a, paths := e.spender(20_000)
	_, writes, _ := paths()
	for _, p := range writes {
		req := httptest.NewRequestWithContext(e.ctx, p[0], p[1], readerFunc(func([]byte) (int, error) {
			t.Errorf("%s %s: the body was read", p[0], p[1])
			return 0, io.EOF
		}))
		req.Header.Set("Authorization", "Bearer "+a.key)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, req)
		if w.Code != 402 {
			t.Errorf("%s %s = %d", p[0], p[1], w.Code)
		}
	}
}

func TestUnknownBudgetRefusesStorageWrites(t *testing.T) {
	e := newEnv(t)
	a, _ := e.spender(1_000_000)
	e.exec("ALTER TABLE api_keys RENAME COLUMN max_spend_micros TO gone")
	before := len(e.fake.Requests())
	a.want(503, "POST", "/v2/datasets", "")
	if n := len(e.fake.Requests()); n != before {
		t.Error("forwarded without knowing the budget")
	}
}
