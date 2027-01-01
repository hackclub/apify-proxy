package billing

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
	"github.com/hackclub/apify-proxy/internal/hcb"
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

// An account changes its organization only while nothing of the old one can
// still change: no run was ever started and nothing was ever paid.
func TestLeavingAnOrganization(t *testing.T) {
	e := newEnv(t)
	a := e.ready(0)
	e.wantLeave("nothing happened", a, nil)
	for _, run := range []string{
		"'start_failed', NULL, NULL, NULL", "'starting', NULL, NULL, NULL", "'uncertain', NULL, NULL, NULL", "'running', 'run1', 0, now()",
		"'finished', 'run1', 2000000, NULL", "'finished', 'run1', 0, NULL", // a free run can get a price
	} {
		e.exec("INSERT INTO runs (account_id, actor_id, state, apify_run_id, cost_micros, check_at) VALUES ($1, 'act', "+run+")", a)
		e.exec("UPDATE reconcile_cursor SET covered_until = now() + interval '1 minute'")
		e.wantLeave(run, a, ErrBound)
		e.exec("DELETE FROM runs")
	}
	for _, micros := range []int64{5_000_000, -5_000_000, 4_000} {
		e.owe(a, micros)
		e.wantLeave("a balance", a, ErrUnpaid)
		e.owe(a, -micros)
		e.wantLeave("balanced", a, nil)
	}
	// HCB can still send back what it accepted.
	e.owe(a, 5_000_000)
	e.sweep()
	e.wantBalance(a, 0)
	e.wantLeave("paid", a, ErrBound)
}

// An account whose organization was taken away can have been paid for.
func TestJoiningAnOrganization(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	join := func(org hcb.Org, want error) {
		t.Helper()
		if err := e.Store.InTx(e.ctx, func(tx pgx.Tx) error { return e.Join(e.ctx, tx, a, &org) }); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", org.ID, err, want)
		}
	}
	one, two := hcb.Org{ID: "org_child1", Slug: "child-one"}, hcb.Org{ID: "org_child2", Slug: "child-two"}
	e.exec("INSERT INTO runs (account_id, actor_id, state, apify_run_id, cost_micros) VALUES ($1, 'act', 'finished', 'run1', 5000000)", a)
	join(one, ErrUnclear)
	for payer, bound := range map[string]error{"org_child1": ErrBound, "child-one": ErrBound, "": nil} {
		e.exec("UPDATE runs SET payer_org_id = $1", payer)
		join(one, nil)
		join(two, bound)
	}
	e.exec("UPDATE runs SET payer_org_id = ''")
	e.sweep()
	join(one, nil)
	join(two, ErrBound)
}

// One-off tokens have accounts of their own, whose runs count too.
func TestRunsOfTokensKeepThePayer(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 0)
	e.exec("UPDATE accounts SET token_org_id = 'org_child1'")
	e.exec("INSERT INTO accounts (name, pool_id, spend_limit_micros) VALUES ('token one', $1, 0)", a)
	e.exec("INSERT INTO runs (account_id, actor_id, state, apify_run_id) SELECT id, 'act', 'running', 'run1' FROM accounts WHERE pool_id IS NOT NULL")
	e.wantLeave("a token's run", a, ErrBound)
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
