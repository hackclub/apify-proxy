package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// caller is one tenant in a test.
type caller struct {
	env     *env
	account string
	keyID   string
	key     string
}

type env struct {
	t     *testing.T
	ctx   context.Context
	store *store.Store
	fake  *fakeapify.Server
	h     *Handler
	srv   *httptest.Server
	logs  *syncBuffer
}

func newEnv(t *testing.T, tweak ...func(*Options)) *env {
	t.Helper()
	t.Parallel()
	e := &env{t: t, ctx: context.Background(), store: testdb.New(t), fake: fakeapify.New(t), logs: &syncBuffer{}}
	client, err := apify.New(e.fake.URL, fakeapify.Token)
	if err != nil {
		t.Fatal(err)
	}
	log := logx.New(e.logs, slog.LevelDebug, fakeapify.Token)
	o := testOptions(e.store, client, log)
	for _, f := range tweak {
		f(&o)
	}
	e.h = New(o)
	e.srv = httptest.NewServer(logx.Requests(log, e.h))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) caller(name string, tweak ...func(*store.NewAccount)) *caller {
	e.t.Helper()
	n := store.NewAccount{Name: name, SpendLimitMicros: 100_000_000}
	for _, f := range tweak {
		f(&n)
	}
	a, err := e.store.CreateAccount(e.ctx, n)
	if err != nil {
		e.t.Fatal(err)
	}
	k, plain, err := e.store.CreateAPIKey(e.ctx, a.ID, "test", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return &caller{env: e, account: a.ID, keyID: k.ID, key: plain}
}

type reply struct {
	status int
	header http.Header
	body   string
}

func (r reply) data(t *testing.T) map[string]any {
	t.Helper()
	var v struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(r.body), &v); err != nil || v.Data == nil {
		t.Fatalf("status %d, no data object in %q (%v)", r.status, r.body, err)
	}
	return v.Data
}

func (r reply) id(t *testing.T) string {
	t.Helper()
	id, _ := r.data(t)["id"].(string)
	return id
}

func (r reply) items(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	list, _ := r.data(t)["items"].([]any)
	for _, v := range list {
		out = append(out, v.(map[string]any))
	}
	return out
}

func (c *caller) try(method, path, body string, header ...string) (reply, error) {
	req, err := http.NewRequest(method, c.env.srv.URL+path, strings.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		return reply{}, err
	}
	if resp == nil {
		return reply{}, io.ErrUnexpectedEOF
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, string(b)}, err
}

func (c *caller) do(method, path, body string, header ...string) reply {
	c.env.t.Helper()
	r, err := c.try(method, path, body, header...)
	if err != nil {
		c.env.t.Fatal(err)
	}
	return r
}

func (c *caller) want(status int, method, path, body string, header ...string) reply {
	c.env.t.Helper()
	r := c.do(method, path, body, header...)
	if r.status != status {
		c.env.t.Fatalf("%s %s = %d %s, want %d", method, path, r.status, r.body, status)
	}
	return r
}

// adopt gives a run that exists upstream to the caller.
func (c *caller) adopt(runID string) fakeapify.Run {
	c.env.t.Helper()
	for _, r := range c.env.fake.Runs() {
		if r.ID != runID {
			continue
		}
		snap, _ := json.Marshal(r.JSON())
		var row string
		err := c.env.store.Pool.QueryRow(c.env.ctx, `INSERT INTO runs (account_id, api_key_id, apify_run_id, actor_id, task_id, state, apify_status,
			snapshot, dataset_id, store_id, queue_id, started_at) VALUES ($1,$2,$3,$4,$5,'finished',$6,$7,$8,$9,$10,$11) RETURNING id`,
			c.account, c.keyID, r.ID, r.ActID, r.TaskID, r.Status, snap, r.Dataset, r.Store, r.Queue, r.Started).Scan(&row)
		if err != nil {
			c.env.t.Fatal(err)
		}
		for kind, id := range map[string]string{"dataset": r.Dataset, "key-value-store": r.Store, "request-queue": r.Queue} {
			if _, err := c.env.store.Pool.Exec(c.env.ctx, "INSERT INTO resources (kind, id, account_id, run_id) VALUES ($1,$2,$3,$4)", kind, id, c.account, row); err != nil {
				c.env.t.Fatal(err)
			}
		}
		return r
	}
	c.env.t.Fatalf("no run %s", runID)
	return fakeapify.Run{}
}
