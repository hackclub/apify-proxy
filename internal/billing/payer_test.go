package billing

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

func (e *env) leave(account string) error {
	return e.Store.InTx(e.ctx, func(tx pgx.Tx) error { return e.Leave(e.ctx, tx, account) })
}

func (e *env) wantLeave(when, account string, want error) {
	e.t.Helper()
	if err := e.leave(account); !errors.Is(err, want) {
		e.t.Errorf("%s: %v, want %v", when, err, want)
	}
}

// An account changes its organization only when the old one owes nothing and
// nothing can still change that.
func TestLeavingAnOrganization(t *testing.T) {
	e := newEnv(t)
	a := e.ready(0)
	e.wantLeave("nothing happened", a, nil)
	e.exec("INSERT INTO runs (account_id, actor_id, state) VALUES ($1, 'act', 'start_failed')", a)
	e.wantLeave("a start that failed", a, nil)
	e.exec("INSERT INTO runs (account_id, actor_id, state, apify_run_id, finished_at) VALUES ($1, 'act', 'starting', 'run1', now())", a)
	e.exec("UPDATE reconcile_cursor SET covered_until = now() + interval '1 minute'")
	for set, want := range map[string]error{
		"state = 'starting'": ErrOpenRuns, "state = 'uncertain'": ErrOpenRuns, "state = 'running'": ErrOpenRuns,
		"state = 'finished', check_at = now() + interval '1 day', cost_micros = 0":                                   ErrOpenRuns,
		"state = 'finished', check_at = NULL, cost_micros = NULL":                                                    ErrOpenRuns,
		"state = 'finished', check_at = NULL, cost_micros = 0, problem = 'missing'":                                  ErrOpenRuns,
		"state = 'finished', check_at = NULL, cost_micros = 0, problem = '', finished_at = now() + interval '1 day'": ErrOpenRuns,
		"state = 'finished', check_at = NULL, cost_micros = 0, problem = '', finished_at = now()":                    nil,
	} {
		e.exec("UPDATE runs SET " + set + " WHERE apify_run_id = 'run1'")
		e.wantLeave(set, a, want)
		e.exec("UPDATE runs SET problem = '', check_at = NULL, cost_micros = 0, finished_at = now() WHERE apify_run_id = 'run1'")
	}
	e.exec("UPDATE runs SET state = 'finished' WHERE apify_run_id = 'run1'")

	e.owe(a, 5_004_000)
	e.wantLeave("unpaid", a, ErrUnpaid)
	e.fake.Change(func() { e.fake.Status = "pending" })
	e.sweep()
	e.wantLeave("under review", a, ErrOpenTransfers)
	e.fake.Edit(func(x *fakehcb.Transfer) { x.Status = "completed" })
	e.reconcile()
	e.wantLeave("paid", a, nil)
	e.wantBalance(a, 0) // the rest of a cent went
	if got := e.text("SELECT kind || amount_micros FROM ledger_entries ORDER BY id DESC LIMIT 1"); got != "credit-4000" {
		t.Error(got)
	}
	e.owe(a, -3_000)
	e.wantLeave("less than a cent too much", a, nil)
	e.wantBalance(a, 0)
	e.owe(a, -2_000_000)
	e.wantLeave("a credit", a, ErrUnpaid)
	e.owe(a, 5_000_000)
	e.age(48 * time.Hour)
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 500, "internal_error") })
	e.sweep()
	e.wantState(StateUnknown)
	e.wantLeave("lost answer", a, ErrOpenTransfers)
	e.must(e.Resolve(e.ctx, e.text("SELECT id::text FROM hcb_transfers WHERE state = 'unknown'"), false))
	e.wantLeave("waits for another try", a, ErrOpenTransfers)
}

// One-off tokens have accounts of their own, whose runs count too.
func TestRunsOfTokensKeepThePayer(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 0)
	e.exec("UPDATE accounts SET token_org_id = 'org_child1'")
	e.exec("INSERT INTO accounts (name, pool_id, spend_limit_micros) VALUES ('token one', $1, 0)", a)
	e.exec("INSERT INTO runs (account_id, actor_id, state, apify_run_id) SELECT id, 'act', 'running', 'run1' FROM accounts WHERE pool_id IS NOT NULL")
	e.wantLeave("a token's run", a, ErrOpenRuns)
}

// The organization changes between the look at the account and the claim.
func TestChargeOfAnOldOrganizationIsDropped(t *testing.T) {
	e := newEnv(t)
	id := e.ready(5_000_000)
	a, err := e.Store.Account(e.ctx, id)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	e.exec("UPDATE accounts SET hcb_org_id = 'org_child2'")
	if x, err := e.claim(context.Background(), a, "org_child1", true); err != nil || x != nil {
		t.Errorf("%+v %v", x, err)
	}
	if n := e.num("SELECT count(*) FROM hcb_transfers"); n != 0 {
		t.Errorf("%d transfers", n)
	}
}

func TestLinkNeedsSomeoneWhoCanPay(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "child-one", 0)
	for _, role := range []string{fakehcb.Reader, fakehcb.Member} {
		for _, staff := range []bool{false, true} {
			e.fake.SetRole("owner", "org_child1", role)
			e.fake.Change(func() { e.fake.Admins = map[string]bool{"owner": staff} })
			if err := e.link(PurposeTransfer, a, "owner"); !errors.Is(err, ErrCannotPay) {
				t.Errorf("%s, staff %v: %v", role, staff, err)
			}
		}
	}
	// A manager of the organization above may pay.
	e.fake.AddOrg(fakehcb.Org{ID: "org_sub", Slug: "sub", Name: "Sub Example", Parent: "org_child2"}, "owner", fakehcb.Reader)
	b := e.account("Beta", "org_sub", 5_000_000)
	e.must(e.link(PurposeTransfer, b, "owner"))
	e.sweep()
	e.wantBalance(b, 0)
	// The ledger reader needs no role.
	e.fake.SetRole("parent", "org_parent", fakehcb.Reader)
	e.must(e.link(PurposeLedger, "", "parent"))
}

// A service user can be in organizations that it cannot pay from. Those are no
// choice, and another connection comes first.
func TestServiceUserPaysOnlyWhereItMay(t *testing.T) {
	e := newEnv(t)
	e.fake.SetRole("service", "org_child1", fakehcb.Reader)
	e.must(e.link(PurposeService, "", "service"))
	can := func() string {
		return e.text("SELECT string_agg(org_id, ' ' ORDER BY org_id) FROM hcb_connection_orgs WHERE can_pay")
	}
	if got := can(); got != "org_child2" {
		t.Errorf("can pay from %s", got)
	}
	if e.Working(e.ctx, "org_child1") != "" || e.Working(e.ctx, "org_parent") != "" || e.Working(e.ctx, "org_child2") == "" {
		t.Error("the wrong organizations work")
	}
	// The role is read again before every sweep.
	e.fake.SetRole("service", "org_child1", fakehcb.Manager)
	e.sweep()
	if got := can(); got != "org_child1 org_child2" {
		t.Errorf("can pay from %s", got)
	}
}
