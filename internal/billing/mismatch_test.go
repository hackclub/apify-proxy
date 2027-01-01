package billing

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
	"github.com/hackclub/apify-proxy/migrations"
)

// restart replaces the service with a new one on the same database.
func (e *env) restart() {
	old := e.Billing
	e.Billing = &Billing{Store: old.Store, Box: old.Box, Log: old.Log, Enabled: true, ParentOrg: old.ParentOrg, HCB: old.HCB,
		MinCents: old.MinCents, Interval: old.Interval, Window: old.Window}
}

// divert moves every transfer out of the parent's ledger.
func (e *env) divert() {
	e.fake.Edit(func(x *fakehcb.Transfer) { x.From, x.To = "org_child1", "org_child2" })
}

// wantHeld checks that no lookup without the payment ends a hold, whatever the
// ledger looks like and however late it is.
func (e *env) wantHeld(account string) {
	e.t.Helper()
	attention := func() string { return e.text("SELECT attention FROM hcb_transfers") }
	e.wantState(StateUnknown + "!")
	why := attention()
	check := func(when string) {
		e.t.Helper()
		e.sweep()
		if s := e.state(); s != StateUnknown+"!" {
			e.t.Fatalf("%s: state %s", when, s)
		}
		if got := attention(); got != why {
			e.t.Errorf("%s: the reason became %q, was %q", when, got, why)
		}
		if n := e.fake.Posts(); n != 1 {
			e.t.Fatalf("%s: sent %d times", when, n)
		}
		e.wantBalance(account, 5_000_000)
	}
	e.reconcile()
	check("within the window")
	e.age(5 * time.Hour)
	e.reconcile()
	check("after the window")
	e.pages(`{"total_count":1,"has_more":false,"data":[null]}`)
	if e.Reconcile(e.ctx) == nil {
		e.t.Error("accepted a broken ledger")
	}
	e.onTransfer(nil)
	check("after a broken ledger")
	e.restart()
	e.reconcile()
	check("after a restart")
	e.exec("UPDATE hcb_connections SET status = 'removed' WHERE purpose = 'ledger'")
	e.reconcile()
	check("without a ledger connection")
	e.must(e.link(PurposeLedger, "", "parent"))
	e.age(60 * 24 * time.Hour)
	e.reconcile()
	e.reconcile()
	check("months later")
}

func TestWrongAnswerIsHeldThroughAbsence(t *testing.T) {
	for name, edit := range wrongAnswers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.answer(edit)
			e.sweep()
			e.divert()
			e.fake.Change(func() { e.fake.AfterTransfer = nil })
			e.wantHeld(a)
		})
	}
}

// odd is evidence in the ledger that does not settle a lost transfer.
var odd = map[string]func(e *env, token string){
	"wrong amount":    func(e *env, token string) { e.fake.Add("org_child1", "org_parent", "x "+token, 501, time.Now()) },
	"wrong sender":    func(e *env, token string) { e.fake.Add("org_child2", "org_parent", "x "+token, 500, time.Now()) },
	"wrong recipient": func(e *env, token string) { e.fake.Add("org_parent", "org_child2", "x "+token, 500, time.Now()) },
	"odd status": func(e *env, token string) {
		e.fake.Add("org_child1", "org_parent", "x "+token, 500, time.Now())
		e.fake.Edit(func(x *fakehcb.Transfer) { x.Status = "scheduled" })
	},
	"two with the token": func(e *env, token string) {
		e.fake.Add("org_child1", "org_parent", "x "+token, 500, time.Now())
		e.fake.Add("org_child1", "org_parent", "y "+token, 500, time.Now())
	},
	"same amount without the token": func(e *env, _ string) { e.fake.Add("org_child1", "org_parent", "by hand", 500, time.Now()) },
}

func TestOddLedgerIsHeldThroughAbsence(t *testing.T) {
	for name, set := range odd {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 500, "internal_error") })
			e.sweep()
			e.onTransfer(nil)
			e.wantState(StateUnknown)
			set(e, e.text("SELECT token FROM hcb_transfers"))
			e.reconcile()
			e.wantState(StateUnknown + "!")
			e.divert()
			e.wantHeld(a)
		})
	}
}

// held makes a payment whose answer named another recipient, and lets lookups
// at the parent fail to find it.
func held(t *testing.T) (*env, string, string) {
	t.Helper()
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.answer(wrongAnswers["wrong recipient"])
	e.sweep()
	e.fake.Change(func() { e.fake.AfterTransfer = nil })
	e.divert()
	e.age(5 * time.Hour)
	e.reconcile()
	e.wantState(StateUnknown + "!")
	return e, a, e.text("SELECT id FROM hcb_transfers")
}

func TestVerifiedMatchEndsAHold(t *testing.T) {
	e, a, _ := held(t)
	e.fake.Edit(func(x *fakehcb.Transfer) { x.To = "org_parent" })
	e.reconcile()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
	if n := e.fake.Posts(); n != 1 {
		t.Errorf("sent %d times", n)
	}
}

func TestOperatorConfirmsAHeldTransfer(t *testing.T) {
	e, a, id := held(t)
	if e.Retry(e.ctx, id) == nil || e.Cancel(e.ctx, id) == nil {
		t.Error("a hold ended without an answer to what happened")
	}
	e.must(e.Resolve(e.ctx, id, true))
	e.reconcile()
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
	if n := e.fake.Posts(); n != 1 {
		t.Errorf("sent %d times", n)
	}
}

func TestOperatorReleasesAHeldTransfer(t *testing.T) {
	e, a, id := held(t)
	e.must(e.Resolve(e.ctx, id, false))
	// The old evidence says nothing about the next attempt: when its answer is
	// lost, absence is proof again.
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 504, "timeout") })
	e.sweep()
	e.onTransfer(nil)
	e.wantState(StateUnknown)
	e.age(5 * time.Hour)
	e.reconcile()
	e.wantState(StateFailed)
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

// A hold for a ledger that could not be read is no evidence of a mismatch.
func TestLostAnswerIsSentAgainOnceTheLedgerIsComplete(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 504, "timeout") })
	e.sweep()
	e.age(5 * time.Hour)
	e.pages(`{"total_count":3,"has_more":true,"data":[`+row("a", 0)+`]}`, `{"total_count":2,"has_more":false,"data":[`+row("b", 0)+`]}`)
	if e.Reconcile(e.ctx) == nil {
		t.Error("accepted a shrinking ledger")
	}
	e.wantState(StateUnknown + "!")
	e.exec("UPDATE hcb_connections SET status = 'removed' WHERE purpose = 'ledger'")
	e.reconcile()
	e.wantState(StateUnknown + "!")
	e.must(e.link(PurposeLedger, "", "parent"))
	e.onTransfer(nil)
	e.reconcile()
	e.wantState(StateFailed)
	e.sweep()
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
	if n := len(e.fake.Transfers()); n != 1 {
		t.Errorf("%d transfers", n)
	}
}

// Transfers that were held before the evidence had its own column stay held.
func TestMigrationKeepsOlderHolds(t *testing.T) {
	sql, err := migrations.FS.ReadFile("0009_transfer_mismatch.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ reason, attention, want string }{
		"wrong answer":              {"HCB reports another recipient.", "HCB answered with another recipient. Check the parent's ledger.", StateUnknown + "!"},
		"wrong answer, overwritten": {"HCB reports another recipient.", "The parent's ledger cannot be read.", StateUnknown + "!"},
		"odd ledger":                {"timeout", "The parent's ledger has this token with another amount.", StateUnknown + "!"},
		"two in the ledger":         {"timeout", "The parent's ledger has 2 transfers with this token.", StateUnknown + "!"},
		"unreadable ledger":         {"timeout", "The parent's ledger cannot be read. Check the ledger connection, or check this transfer by hand.", StateFailed},
		"lost answer":               {"timeout", "", StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.exec("ALTER TABLE hcb_transfers DROP COLUMN mismatch")
			e.exec(`INSERT INTO hcb_transfers (account_id, from_org_id, to_org_id, amount_cents, token, state, sent_at, last_error, attention)
				VALUES ($1, 'org_child1', 'org_parent', 500, 'token-from-before', 'unknown', now() - interval '5 hours', $2, $3)`, a, c.reason, c.attention)
			e.exec(strings.TrimSpace(string(sql)))
			// Cached plans describe the table as it was.
			e.Store.Pool.Reset()
			e.reconcile()
			e.wantState(c.want)
		})
	}
}
