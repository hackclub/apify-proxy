package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/app"
	"github.com/hackclub/apify-proxy/internal/config"
	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/fakehcb"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

var quick = limits{linger: 50 * time.Millisecond, drain: 450 * time.Millisecond, settle: 4 * time.Second}

// world is the service with fakes around it, and one account that is linked
// to HCB.
type world struct {
	t       *testing.T
	store   *store.Store
	apify   *fakeapify.Server
	hcb     *fakehcb.Server
	cfg     *config.Config
	account string
	key     string
	addr    string
	// free ends every hang once the stop is measured.
	free chan struct{}
}

// hang imitates a server that does not answer for longer than stopping may take.
func (w *world) hang() {
	select {
	case <-w.free:
	case <-time.After(9 * time.Second):
	}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	t.Parallel()
	w := &world{t: t, store: testdb.New(t), apify: fakeapify.New(t), hcb: fakehcb.New(t), free: make(chan struct{})}
	vars := map[string]string{
		"DATABASE_URL": "postgres://unused.example.com/x", "PUBLIC_URL": "https://proxy.example.com", "APIFY_TOKEN": fakeapify.Token,
		"APIFY_BASE_URL": w.apify.URL, "HCB_BASE_URL": w.hcb.URL, "HCB_CLIENT_ID": fakehcb.ClientID, "HCB_CLIENT_SECRET": fakehcb.ClientSecret,
		"HCB_PARENT_ORG_ID": "org_parent", "TOKEN_ENCRYPTION_KEY": strings.Repeat("07", 32), "ADMIN_USERNAME": "operator", "ADMIN_PASSWORD": "admin-password-example",
		"BILLING_ENABLED": "true", "BILLING_INTERVAL": "20ms", "WORKER_INTERVAL": "20ms", "RUN_RECONCILE_INTERVAL": "30ms",
	}
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	w.cfg = cfg
	a, err := w.store.CreateAccount(t.Context(), store.NewAccount{Name: "Alpha", HCBOrgID: "org_child1", SpendLimitMicros: 50_000_000})
	if err != nil || a == nil {
		t.Fatal(err)
	}
	w.account = a.ID
	if _, w.key, err = w.store.CreateAPIKey(t.Context(), a.ID, "test", nil); err != nil {
		t.Fatal(err)
	}
	stop := w.start()
	w.link()
	stop()
	return w
}

// link connects a service user. One browser starts and finishes that.
func (w *world) link() {
	w.t.Helper()
	var cookies []*http.Cookie
	send := func(method, path, body string) []byte {
		req, err := http.NewRequest(method, "http://"+w.addr+path, strings.NewReader(body))
		if err != nil {
			w.t.Fatal(err)
		}
		req.SetBasicAuth("operator", "admin-password-example")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil || r == nil {
			w.t.Fatal(err)
		}
		defer r.Body.Close()
		out, err := io.ReadAll(r.Body)
		if err != nil || r.StatusCode != http.StatusOK {
			w.t.Fatalf("%s %s: %d %s %v", method, path, r.StatusCode, out, err)
		}
		cookies = r.Cookies()
		return out
	}
	var page struct{ URL string }
	if err := json.Unmarshal(send("POST", "/admin/api/connections/link", `{"purpose":"service"}`), &page); err != nil {
		w.t.Fatal(err)
	}
	u, err := url.Parse(page.URL)
	if err != nil || u == nil {
		w.t.Fatal(err)
	}
	code := w.hcb.Approve("service", u.Query().Get("scope"))
	send("GET", "/oauth/hcb/callback?"+url.Values{"state": {u.Query().Get("state")}, "code": {code}}.Encode(), "")
}

// start runs the service. The returned function stops it as a signal does and
// reports how long that took.
func (w *world) start() func() time.Duration {
	w.t.Helper()
	a, err := app.New(w.cfg, w.store, quiet())
	if err != nil || a == nil {
		w.t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		w.t.Fatal(err)
	}
	w.addr = l.Addr().String()
	ctx, signal := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		finished, err := operate(ctx, &http.Server{Handler: a.Handler(), ReadHeaderTimeout: time.Second}, l, a, quick)
		if err == nil && !finished {
			err = fmt.Errorf("work was still going on")
		}
		done <- err
	}()
	return func() time.Duration {
		w.t.Helper()
		began := time.Now()
		signal()
		if err := <-done; err != nil {
			w.t.Error(err)
		}
		return time.Since(began)
	}
}

func (w *world) try(method, path, body string) (int, string, error) {
	req, err := http.NewRequest(method, "http://"+w.addr+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if req.Header.Set("Authorization", "Bearer "+w.key); strings.HasPrefix(path, "/admin/") {
		req.SetBasicAuth("operator", "admin-password-example")
	}
	r, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return 0, "", err
	}
	if r == nil {
		return 0, "", io.ErrUnexpectedEOF
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return r.StatusCode, string(b), err
}

func (w *world) send(method, path, body string) string {
	w.t.Helper()
	status, out, err := w.try(method, path, body)
	if err != nil || status/100 != 2 {
		w.t.Fatalf("%s %s: %d %s %v", method, path, status, out, err)
	}
	return out
}

func (w *world) owe(cents int) {
	w.t.Helper()
	w.send("POST", "/admin/api/accounts/"+w.account+"/ledger", fmt.Sprintf(`{"kind":"charge","amount_usd":"%d.%02d","note":"test"}`, cents/100, cents%100))
}

func (w *world) text(sql string) (s string) {
	w.t.Helper()
	if err := w.store.Pool.QueryRow(w.t.Context(), sql).Scan(&s); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *world) exec(sql string) {
	w.t.Helper()
	if _, err := w.store.Pool.Exec(w.t.Context(), sql); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(6 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("%s did not happen", what)
		}
	}
}

func (w *world) wantTook(took, most time.Duration) {
	w.t.Helper()
	close(w.free)
	if took > most {
		w.t.Errorf("stopping took %s, want at most %s", took, most)
	}
}

const (
	transferState = "SELECT coalesce((SELECT state || ' ' || attempts || CASE WHEN attention <> '' THEN '!' ELSE '' END FROM hcb_transfers), '')"
	balance       = "SELECT coalesce(sum(amount_micros), 0)::text FROM ledger_entries"
)

// paidOnce restarts the service and waits until the debt is paid exactly once.
func (w *world) paidOnce() {
	w.t.Helper()
	w.hcb.Change(func() { w.hcb.Intercept, w.hcb.AfterTransfer = nil, nil })
	stop := w.start()
	defer stop()
	w.eventually("the payment", func() bool { return w.text(balance) == "0" })
	time.Sleep(100 * time.Millisecond)
	if x := w.hcb.Transfers(); len(x) != 1 {
		w.t.Errorf("%d transfers at HCB", len(x))
	}
}

// onPost runs f for the nth transfer request. It may answer.
func (w *world) onPost(sent chan<- int, f func(n int, rw http.ResponseWriter) bool) {
	n := 0
	w.hcb.Change(func() {
		w.hcb.Intercept = func(rw http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/transfers") {
				return false
			}
			n++
			sent <- n
			return f(n, rw)
		}
	})
}

func TestStopDuringARefusedTransferDoesNotSendAgain(t *testing.T) {
	w := newWorld(t)
	sent := make(chan int, 9)
	w.onPost(sent, func(n int, rw http.ResponseWriter) bool {
		if n > 1 {
			w.hang()
			return false
		}
		time.Sleep(200 * time.Millisecond)
		fakehcb.Fail(rw, 401, "invalid_auth")
		return true
	})
	stop := w.start()
	w.owe(500)
	<-sent
	w.wantTook(stop(), 2*time.Second)
	if s := w.text(transferState); s != "failed 0" || w.hcb.Posts() != 1 {
		t.Errorf("transfer %q after %d requests", s, w.hcb.Posts())
	}
	w.paidOnce()
}

func TestStopWhileATransferHangs(t *testing.T) {
	for name, exists := range map[string]bool{"it happened": true, "it did not happen": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			sent := make(chan int, 9)
			w.onPost(sent, func(int, http.ResponseWriter) bool {
				if exists {
					token := w.text("SELECT token FROM hcb_transfers")
					w.hcb.Add("org_child1", "org_parent", "Apify usage "+token, 500, time.Now())
				}
				w.hang()
				return true
			})
			stop := w.start()
			w.owe(500)
			<-sent
			w.wantTook(stop(), 2*time.Second)
			if s := w.text(transferState); s != "unknown 1" || w.hcb.Posts() != 1 {
				t.Errorf("transfer %q after %d requests", s, w.hcb.Posts())
			}
			if !exists {
				w.exec("UPDATE hcb_transfers SET sent_at = sent_at - interval '3 hours'")
			}
			w.paidOnce()
		})
	}
}

func TestStopWhileATokenRefreshHangs(t *testing.T) {
	w := newWorld(t)
	w.hcb.ExpireAccess()
	w.exec("UPDATE hcb_connections SET access_expires_at = now()")
	began := make(chan int, 9)
	w.hcb.Change(func() {
		w.hcb.Intercept = func(rw http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/oauth/token") {
				return false
			}
			began <- 1
			w.hang()
			fakehcb.Fail(rw, 503, "service_unavailable")
			return true
		}
	})
	stop := w.start()
	w.owe(500)
	<-began
	w.wantTook(stop(), 2*time.Second)
	if w.hcb.Posts() != 0 {
		t.Error("sent without a token")
	}
	w.paidOnce()
}

func TestStopLetsAQuickTransferFinish(t *testing.T) {
	w := newWorld(t)
	sent := make(chan int, 9)
	w.onPost(sent, func(int, http.ResponseWriter) bool { time.Sleep(250 * time.Millisecond); return false })
	stop := w.start()
	w.owe(500)
	<-sent
	w.wantTook(stop(), 2*time.Second)
	if s := w.text(transferState); s != "completed 1" || w.text(balance) != "0" {
		t.Errorf("transfer %q, balance %s", s, w.text(balance))
	}
}

func TestStopWhileAStartHangs(t *testing.T) {
	w := newWorld(t)
	began := make(chan int, 1)
	w.apify.Change(func() {
		w.apify.AfterStart = func(http.ResponseWriter, *fakeapify.Run) bool { began <- 1; w.hang(); return true }
	})
	stop := w.start()
	go func() { _, _, _ = w.try("POST", "/v2/acts/actPublic1/runs", "{}") }()
	<-began
	w.wantTook(stop(), 2*time.Second)
	if s := w.text("SELECT state FROM runs"); s != "uncertain" {
		t.Errorf("run %s", s)
	}
	w.apify.Change(func() { w.apify.AfterStart = nil })
	again := w.start()
	defer again()
	w.eventually("the recovery", func() bool { return w.text("SELECT state FROM runs") == "finished" })
	if n := len(w.apify.Runs()); n != 1 {
		t.Errorf("%d runs", n)
	}
}

func TestIdleStopIsQuick(t *testing.T) {
	w := newWorld(t)
	stop := w.start()
	w.send("GET", "/health", "")
	w.wantTook(stop(), 500*time.Millisecond)
}

// stuck ignores every request to stop.
type stuck struct{ free chan struct{} }

func (s stuck) Work(context.Context)          { <-s.free }
func (s stuck) End()                          {}
func (s stuck) Wait(ctx context.Context) bool { return true }

func TestStopDoesNotWaitForStuckWork(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, signal := context.WithCancel(t.Context())
	signal()
	s := stuck{make(chan struct{})}
	defer close(s.free)
	began := time.Now()
	finished, err := operate(ctx, &http.Server{ReadHeaderTimeout: time.Second}, l, s, limits{0, 50 * time.Millisecond, 50 * time.Millisecond})
	if finished || err != nil || time.Since(began) > time.Second {
		t.Errorf("%v %v after %s", finished, err, time.Since(began))
	}
}
