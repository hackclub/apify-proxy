package billing

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

type env struct {
	*Billing
	t    *testing.T
	ctx  context.Context
	fake *fakehcb.Server
	logs bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	e := &env{t: t, ctx: context.Background(), fake: fakehcb.New(t)}
	box, err := secret.NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	e.Billing = &Billing{
		Store: testdb.New(t), Box: box, Log: logx.New(&e.logs, slog.LevelDebug), Enabled: true, ParentOrg: "parent-example",
		HCB:      &hcb.Client{Base: e.fake.URL, ClientID: fakehcb.ClientID, ClientSecret: fakehcb.ClientSecret, RedirectURL: "https://proxy.example.com/oauth/hcb/callback", HTTP: &http.Client{Timeout: 2 * time.Second}},
		MinCents: 100, Interval: 24 * time.Hour, Window: 2 * time.Hour,
	}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.Store.Pool.Exec(e.ctx, sql, args...)
	e.must(err)
}

func (e *env) num(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	e.must(e.Store.Pool.QueryRow(e.ctx, sql, args...).Scan(&n))
	return n
}

func (e *env) text(sql string, args ...any) string {
	e.t.Helper()
	var s string
	e.must(e.Store.Pool.QueryRow(e.ctx, sql, args...).Scan(&s))
	return s
}

func (e *env) account(name, org string, owes int64) string {
	e.t.Helper()
	a, err := e.Store.CreateAccount(e.ctx, store.NewAccount{Name: name, HCBOrgID: org, SpendLimitMicros: 1 << 40})
	if err != nil || a == nil {
		e.t.Fatal(err)
	}
	e.owe(a.ID, owes)
	return a.ID
}

func (e *env) owe(account string, micros int64) {
	e.t.Helper()
	e.exec("INSERT INTO ledger_entries (account_id, kind, amount_micros) VALUES ($1, 'usage', $2)", account, micros)
}

// link connects a user through the whole OAuth flow.
func (e *env) link(p Purpose, account, user string) error {
	e.t.Helper()
	l, err := e.StartLink(e.ctx, p, account)
	if err != nil || l == nil {
		e.t.Fatal(err)
	}
	u, err := url.Parse(l.URL)
	if err != nil || u == nil {
		e.t.Fatal(err)
	}
	_, err = e.FinishLink(e.ctx, u.Query().Get("state"), e.fake.Approve(user, u.Query().Get("scope")), l.Secret)
	return err
}

// ready makes one linked account that owes an amount, and a ledger reader.
func (e *env) ready(owes int64) string {
	e.t.Helper()
	a := e.account("Alpha", "org_child1", owes)
	e.must(e.link(PurposeTransfer, a, "owner"))
	e.must(e.link(PurposeLedger, "", "parent"))
	return a
}

func (e *env) sweep() {
	e.t.Helper()
	_, err := e.Sweep(e.ctx, false)
	e.must(err)
}

func (e *env) reconcile() {
	e.t.Helper()
	e.must(e.Reconcile(e.ctx))
}

func (e *env) state() string {
	e.t.Helper()
	return e.text("SELECT state || CASE WHEN attention <> '' THEN '!' ELSE '' END FROM hcb_transfers ORDER BY created_at DESC LIMIT 1")
}

func (e *env) wantState(want string) {
	e.t.Helper()
	if got := e.state(); got != want {
		e.t.Fatalf("transfer is %q, want %q: %s", got, want, e.text("SELECT last_error || ' / ' || attention FROM hcb_transfers ORDER BY created_at DESC LIMIT 1"))
	}
}

func (e *env) wantBalance(account string, want int64) {
	e.t.Helper()
	got, err := Balance(e.ctx, e.Store.Pool, account)
	e.must(err)
	if got != want {
		e.t.Fatalf("balance %d, want %d", got, want)
	}
}

// age moves transfers into the past.
func (e *env) age(d time.Duration) {
	e.t.Helper()
	e.exec(`UPDATE hcb_transfers SET created_at = created_at - $1::interval, sent_at = sent_at - $1::interval,
		next_attempt_at = next_attempt_at - $1::interval`, d)
}

func (e *env) onTransfer(f func(w http.ResponseWriter)) {
	e.fake.Change(func() {
		e.fake.Intercept = nil
		if f != nil {
			e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/transfers") {
					return false
				}
				f(w)
				return true
			}
		}
	})
}

func TestTransferMovesWholeCentsAndCarriesTheRest(t *testing.T) {
	e := newEnv(t)
	a := e.ready(12_345_678)
	e.sweep()
	e.wantState(StateCompleted)
	x := e.fake.Transfers()
	if len(x) != 1 || x[0].From != "org_child1" || x[0].To != "org_parent" || x[0].Cents != 1234 {
		t.Fatalf("%+v", x)
	}
	if token := e.text("SELECT token FROM hcb_transfers"); !strings.Contains(x[0].Name, token) || len(token) < 16 {
		t.Errorf("name %q does not carry the token %q", x[0].Name, token)
	}
	e.wantBalance(a, 5_678)
	e.owe(a, 994_321) // one micro short of a dollar
	e.age(25 * time.Hour)
	e.sweep()
	if len(e.fake.Transfers()) != 1 {
		t.Fatal("billed below the minimum")
	}
	e.owe(a, -2_000_000) // a credit after a payment
	e.owe(a, 1_500_000)
	e.sweep()
	if len(e.fake.Transfers()) != 1 {
		t.Fatal("billed while the account has credit")
	}
	e.owe(a, 500_003)
	e.sweep()
	if x = e.fake.Transfers(); len(x) != 2 || x[1].Cents != 100 {
		t.Fatalf("%+v", x)
	}
	e.wantBalance(a, 2)
}

func TestBillingInterval(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.sweep()
	e.owe(a, 5_000_000)
	e.sweep()
	if n := len(e.fake.Transfers()); n != 1 {
		t.Fatalf("%d transfers within one interval", n)
	}
	if _, err := e.Sweep(e.ctx, true); err != nil || len(e.fake.Transfers()) != 2 {
		t.Errorf("a manual sweep waits for the interval: %v", err)
	}
}

func TestBillingDisabledMovesNothing(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	e.Enabled = false
	if _, err := e.Sweep(e.ctx, true); !errors.Is(err, ErrDisabled) {
		t.Errorf("%v", err)
	}
	if e.fake.Posts() != 0 || e.num("SELECT count(*) FROM hcb_transfers") != 0 {
		t.Error("billing is off but a transfer was made")
	}
}

func TestTransferIsRecordedBeforeItIsSent(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	var before int64
	e.onTransfer(func(w http.ResponseWriter) {
		_ = e.Store.Pool.QueryRow(e.ctx, "SELECT count(*) FROM hcb_transfers WHERE state = 'pending' AND sent_at IS NOT NULL").Scan(&before)
		fakehcb.Fail(w, 400, "invalid_operation")
	})
	e.sweep()
	if before != 1 {
		t.Error("the request went out before its record was committed")
	}
}

func TestConcurrentSweepsSendOneTransfer(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := e.Sweep(e.ctx, true); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := e.fake.Posts(); n != 1 {
		t.Errorf("%d transfers sent", n)
	}
	e.wantBalance(a, 0)
}

func TestUnlinkedAccountsAreSkipped(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 5_000_000)
	e.account("Orgless", "", 5_000_000)
	e.sweep()
	if e.num("SELECT count(*) FROM hcb_transfers") != 0 {
		t.Error("a transfer without a connection")
	}
	e.must(e.link(PurposeService, "", "service"))
	e.sweep()
	e.wantBalance(a, 0)
}

func TestRefusedTransferRetriesThenSuspends(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 400, "invalid_operation") })
	e.sweep()
	e.wantState(StateFailed)
	e.sweep()
	if e.fake.Posts() != 1 {
		t.Fatal("retried without a pause")
	}
	e.owe(a, 1_000_000)
	for i := 2; i <= 5; i++ {
		if s := e.text("SELECT status FROM accounts"); s != store.AccountActive {
			t.Fatalf("suspended after %d attempts", i-1)
		}
		e.age(5 * time.Hour)
		e.sweep()
		if e.fake.Posts() != i {
			t.Fatalf("%d requests after attempt %d", e.fake.Posts(), i)
		}
	}
	e.wantState(StateFailed + "!")
	if s := e.text("SELECT status || ' ' || suspended_reason FROM accounts"); s != "suspended payment_failed" {
		t.Errorf("account is %s", s)
	}
	e.age(100 * time.Hour)
	e.sweep()
	if e.fake.Posts() != 5 {
		t.Error("kept retrying after giving up")
	}
	e.onTransfer(nil)
	e.must(e.Retry(e.ctx, e.text("SELECT id FROM hcb_transfers")))
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 1_000_000)
	if s := e.text("SELECT status FROM accounts"); s != store.AccountActive {
		t.Error("still suspended after the payment")
	}
	if err := e.Retry(e.ctx, e.text("SELECT id FROM hcb_transfers")); err == nil {
		t.Error("a completed transfer can be sent again")
	}
}

func TestPaymentDoesNotLiftAManualSuspension(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.must(e.Store.SuspendAccount(e.ctx, a, "abuse"))
	e.sweep()
	e.wantState(StateCompleted)
	if s := e.text("SELECT status FROM accounts"); s != store.AccountSuspended {
		t.Error("a payment lifted a manual suspension")
	}
}

func TestForbiddenTransferNeedsAttentionAtOnce(t *testing.T) {
	for _, status := range []int{403, 404} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, status, "not_authorized") })
			e.sweep()
			e.wantState(StateFailed + "!")
			e.owe(a, 5_000_000)
			e.age(48 * time.Hour)
			e.sweep()
			if e.fake.Posts() != 1 {
				t.Error("sent again without an operator")
			}
		})
	}
}

func TestExpiredAccessTokenIsRefreshedOnce(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.ExpireAccess()
	e.sweep()
	e.wantBalance(a, 0)
	if e.fake.Refreshes() != 1 {
		t.Errorf("%d refreshes", e.fake.Refreshes())
	}
}

func TestRevokedConnection(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.RevokeAll()
	e.sweep()
	if n := e.num("SELECT count(*) FROM hcb_connections WHERE status = 'invalid'"); n != 1 {
		t.Errorf("%d connections marked invalid", n)
	}
	if e.num("SELECT count(*) FROM hcb_transfers WHERE state = 'unknown'") != 0 {
		t.Error("a request that was refused counts as unknown")
	}
	e.must(e.link(PurposeTransfer, a, "owner"))
	e.exec("UPDATE hcb_transfers SET next_attempt_at = now() WHERE next_attempt_at IS NOT NULL")
	for _, id := range e.ids("SELECT id FROM hcb_transfers WHERE attention <> ''") {
		e.must(e.Retry(e.ctx, id))
	}
	e.sweep()
	e.wantBalance(a, 0)
}

func (e *env) ids(sql string) (out []string) {
	e.t.Helper()
	rows, err := e.Store.Pool.Query(e.ctx, sql)
	e.must(err)
	out, err = pgx.CollectRows(rows, pgx.RowTo[string])
	e.must(err)
	return out
}

func TestUnreachableServerIsSafeToRetry(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	// A link that works but a server that is gone.
	e.HCB.Base = "http://127.0.0.1:1"
	e.sweep()
	e.wantState(StateFailed)
}

// lost makes the next transfers happen without a readable answer.
func lost(name string) func(http.ResponseWriter) bool {
	return map[string]func(http.ResponseWriter) bool{
		"server error": func(w http.ResponseWriter) bool { fakehcb.Fail(w, 500, "internal_error"); return true },
		"unavailable":  func(w http.ResponseWriter) bool { fakehcb.Fail(w, 503, "service_unavailable"); return true },
		"dropped":      func(http.ResponseWriter) bool { panic(http.ErrAbortHandler) },
		"truncated":    func(w http.ResponseWriter) bool { w.WriteHeader(201); _, _ = w.Write([]byte(`{"id":"xf`)); return true },
		"not json":     func(w http.ResponseWriter) bool { w.WriteHeader(201); _, _ = w.Write([]byte(`<html>`)); return true },
		"no id":        func(w http.ResponseWriter) bool { w.WriteHeader(201); _, _ = w.Write([]byte(`{}`)); return true },
	}[name]
}

func TestLostAnswerIsNeverResent(t *testing.T) {
	for _, name := range []string{"server error", "unavailable", "dropped", "truncated", "not json", "no id"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.fake.Change(func() { e.fake.AfterTransfer = lost(name) })
			e.sweep()
			e.wantState(StateUnknown)
			e.wantBalance(a, 5_000_000)
			e.owe(a, 9_000_000)
			e.age(72 * time.Hour)
			for range 3 {
				if _, err := e.Sweep(e.ctx, true); err != nil {
					t.Fatal(err)
				}
			}
			if n := e.fake.Posts(); n != 1 {
				t.Fatalf("%d transfers sent while the first is unknown", n)
			}
			e.reconcile()
			e.wantState(StateCompleted)
			e.wantBalance(a, 9_000_000)
			e.reconcile()
			e.wantBalance(a, 9_000_000)
		})
	}
}

func TestTransferThatNeverHappenedIsSentAgainAfterTheWindow(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 500, "internal_error") })
	e.sweep()
	e.onTransfer(nil)
	e.age(time.Hour)
	e.reconcile()
	e.wantState(StateUnknown)
	e.age(90 * time.Minute)
	e.reconcile()
	e.wantState(StateFailed)
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
	if x := e.fake.Transfers(); len(x) != 1 || e.num("SELECT count(*) FROM hcb_transfers") != 1 {
		t.Errorf("%+v", x)
	}
}

func TestUnknownStaysUnknownWithoutEvidence(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 5_000_000)
	e.must(e.link(PurposeTransfer, a, "owner"))
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 500, "internal_error") })
	e.sweep()
	e.age(30 * time.Hour)
	e.reconcile()
	e.wantState(StateUnknown + "!")
	e.must(e.link(PurposeLedger, "", "parent"))
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/transactions") {
				fakehcb.Fail(w, 500, "internal_error")
				return true
			}
			return false
		}
	})
	if err := e.Reconcile(e.ctx); err == nil {
		t.Error("a failed listing looks like success")
	}
	e.wantState(StateUnknown + "!")
	e.onTransfer(nil)
	e.reconcile()
	e.wantState(StateFailed)
}

func TestAmbiguousEvidenceNeedsAPerson(t *testing.T) {
	now := time.Now()
	for name, set := range map[string]func(e *env, token string){
		"same amount without a token": func(e *env, _ string) { e.fake.Add("org_child1", "org_parent", "by hand", 500, now) },
		"two with the token": func(e *env, token string) {
			e.fake.Add("org_child1", "org_parent", "x "+token, 500, now)
			e.fake.Add("org_child1", "org_parent", "y "+token, 500, now)
		},
		"wrong amount": func(e *env, token string) { e.fake.Add("org_child1", "org_parent", "x "+token, 501, now) },
		"wrong sender": func(e *env, token string) { e.fake.Add("org_child2", "org_parent", "x "+token, 500, now) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 500, "internal_error") })
			e.sweep()
			e.onTransfer(nil)
			set(e, e.text("SELECT token FROM hcb_transfers"))
			e.age(3 * time.Hour)
			e.reconcile()
			e.wantState(StateUnknown + "!")
			e.wantBalance(a, 5_000_000)
			if _, err := e.Sweep(e.ctx, true); err != nil || e.fake.Posts() != 1 {
				t.Error("sent another transfer")
			}
			id := e.text("SELECT id FROM hcb_transfers")
			if err := e.Retry(e.ctx, id); err == nil {
				t.Error("an unknown transfer can be sent again without a decision")
			}
			e.must(e.Resolve(e.ctx, id, true))
			e.wantState(StateCompleted)
			e.wantBalance(a, 0)
		})
	}
}

func TestOperatorDecidesThatATransferDidNotHappen(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 500, "internal_error") })
	e.sweep()
	e.onTransfer(nil)
	e.must(e.Resolve(e.ctx, e.text("SELECT id FROM hcb_transfers"), false))
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

func TestReconcileReadsEveryPage(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() { e.fake.AfterTransfer = lost("dropped") })
	e.sweep()
	for i := range 230 {
		e.fake.Add("org_child2", "org_parent", "other", int64(i+1000), time.Now().Add(time.Minute))
	}
	e.reconcile()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

func TestCrashDuringSendBecomesUnknown(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.exec(`INSERT INTO hcb_transfers (account_id, from_org_id, to_org_id, amount_cents, token, state, sent_at)
		VALUES ($1, 'org_child1', 'org_parent', 500, 'token-of-the-crash', 'pending', now())`, a)
	e.reconcile()
	e.wantState(StatePending)
	e.age(3 * time.Hour)
	e.reconcile()
	e.wantState(StateFailed)
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

func TestTransferRejectedAfterReview(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() { e.fake.Status = "pending" })
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
	e.reconcile()
	e.wantBalance(a, 0)
	e.fake.Edit(func(x *fakehcb.Transfer) { x.Status = "rejected" })
	e.reconcile()
	e.wantState(StateFailed + "!")
	e.wantBalance(a, 5_000_000)
	e.reconcile()
	e.wantBalance(a, 5_000_000)
	e.fake.Change(func() { e.fake.Status = "" })
	e.must(e.Retry(e.ctx, e.text("SELECT id FROM hcb_transfers")))
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

func TestImmediateRejection(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() { e.fake.Status = "rejected" })
	e.sweep()
	e.wantState(StateFailed + "!")
	e.wantBalance(a, 5_000_000)
}
