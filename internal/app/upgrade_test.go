package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/migrations"
)

// Edits that the admin site of an earlier version made without a trace.
const (
	cleared = "UPDATE accounts SET hcb_org_id = NULL, updated_at = now()"
	moved   = "UPDATE accounts SET hcb_org_id = 'org_child2', updated_at = now()"
	renamed = "UPDATE accounts SET name = 'Renamed', updated_at = now()"
)

// upgrade takes the database back to before runs had a payer, makes an edit as
// the version from then did, and migrates again.
func (e *env) upgrade(edit string) {
	e.t.Helper()
	e.stop()
	sql, err := migrations.FS.ReadFile("0013_run_payer.up.sql")
	if err != nil {
		e.t.Fatal(err)
	}
	for _, q := range []string{"ALTER TABLE runs DROP COLUMN payer_org_id", edit, string(sql)} {
		if _, err := e.store.Pool.Exec(e.t.Context(), q); err != nil {
			e.t.Fatal(err)
		}
	}
	e.start()
}

// old is an account with one settled run from before the upgrade.
type old struct {
	*env
	b            *browser
	id, key, run string
}

// oldRun makes one. The edit happens after the run.
func oldRun(t *testing.T, org, cost, before, edit string) *old {
	t.Helper()
	o := &old{env: newEnvMore(t, "BILLING_INTERVAL", "1h")}
	o.id, o.key = o.account("Alpha", org)
	if org == "" {
		o.exec("UPDATE accounts SET hcb_org_id = NULL")
	}
	o.connect("/connections/link", `{"purpose":"service"}`, "service")
	o.costs(cost)
	o.run = str(o.must(o.key, "call-actor", `{"actor":"example/scraper","input":{}}`)["runId"])
	o.settled()
	o.eventually("the run list", func() bool {
		return o.count("SELECT count(*) FROM runs, reconcile_cursor WHERE finished_at > covered_until") == 0
	})
	switch before {
	case "paid":
		o.admin(200, "POST", "/sweep", "")
	case "credit":
		o.admin(201, "POST", "/accounts/"+o.id+"/ledger", fmt.Sprintf(`{"kind":"credit","amount_usd":%q,"note":"a gift"}`, cost))
	}
	o.upgrade(edit)
	o.b = o.operator("owner")
	o.b.signInAdmin()
	return o
}

func (o *old) exec(sql string) {
	o.t.Helper()
	if _, err := o.store.Pool.Exec(o.t.Context(), sql); err != nil {
		o.t.Fatal(err)
	}
}

func (o *old) link(status int, org, words string) {
	o.t.Helper()
	if v := o.b.json(status, "PUT", "/admin/api/accounts/"+o.id, fmt.Sprintf(`{"name":"Alpha","hcb_org_id":%q}`, org)); status != 200 && !strings.Contains(str(v["error"]), words) {
		o.t.Errorf("%v", v)
	}
}

func (o *old) answer(status int, same bool) {
	o.t.Helper()
	o.b.json(status, "POST", "/admin/api/accounts/"+o.id+"/old-runs", fmt.Sprintf(`{"same_organization":%t}`, same))
}

// corrected changes the cost at Apify, and lets the owner read the run.
func (o *old) corrected(usd string, micros int) {
	o.t.Helper()
	o.apify.SetCost(o.run, usd)
	if r := o.proxy(o.key, "GET", "/v2/actor-runs/"+o.run, ""); r.status != 200 {
		o.t.Fatalf("%d %s", r.status, r.body)
	}
	o.eventually("the new cost", func() bool {
		return o.count(fmt.Sprintf("SELECT count(*) FROM runs WHERE apify_run_id = '%s' AND cost_micros = %d", o.run, micros)) == 1
	})
}

// want sweeps, and compares all that the two organizations ever paid.
func (o *old) want(when string, one, two int64, balance string) {
	o.t.Helper()
	o.b.json(200, "POST", "/admin/api/sweep", "")
	if a, b := o.paid("org_child1"), o.paid("org_child2"); a != one || b != two || o.balance(o.id) != balance {
		o.t.Errorf("%s: one paid %d, two paid %d, balance %s; want %d, %d, %s", when, a, b, o.balance(o.id), one, two, balance)
	}
}

func (o *old) held() []map[string]any {
	o.t.Helper()
	return items(o.b.json(200, "GET", "/admin/api/held-runs", ""))
}

// Nothing tells that the account had an organization when its run was free or
// covered by a credit. So the next one does not get it without an answer.
func TestClearedOrganizationKeepsItsRuns(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		cost, before, later string
		micros              int
	}{
		"free":    {"0", "", "3", 3_000_000},
		"credit":  {"2", "credit", "1", 1_000_000},
		"no edit": {"0", "", "0", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := oldRun(t, "org_child1", c.cost, c.before, cleared)
			for _, org := range []string{"org_child2", "org_child1"} {
				o.link(409, org, "Attention page")
			}
			o.answer(409, false) // the next organization would pay the balance
			if v := o.held(); len(v) != 1 || v[0]["unclear"] != true || o.b.json(200, "GET", "/admin/api/overview", "")["accounts_with_unclear_runs"] != 1.0 {
				t.Errorf("%v", v)
			}
			o.corrected(c.later, c.micros)
			o.want("corrected", 0, 0, "0")
			// New work of another account is not held up.
			other := str(o.b.json(201, "POST", "/admin/api/accounts", `{"name":"Beta","hcb_org_id":"org_child2"}`)["id"])
			key := str(o.b.json(201, "POST", "/admin/api/accounts/"+other+"/keys", `{"name":"k"}`)["key"])
			o.costs("2")
			o.must(key, "call-actor", `{"actor":"example/scraper","input":{"n":2}}`)
			o.settled()
			o.want("new work", 0, 200, "0")
		})
	}
}

// The same without the step in between.
func TestChangedOrganizationDoesNotGetOldRuns(t *testing.T) {
	t.Parallel()
	o := oldRun(t, "org_child1", "0", "", moved)
	o.corrected("3", 3_000_000)
	o.want("free, then higher", 0, 0, "0")
	// Going on with it would mix the costs.
	for _, op := range []string{"reboot", "metamorph?targetActorId=actPublic2", "resurrect"} {
		if r := o.proxy(o.key, "POST", "/v2/actor-runs/"+o.run+"/"+op, ""); r.status != 403 || !strings.Contains(r.body, "run-of-another-organization") {
			t.Errorf("%s: %d %s", op, r.status, r.body)
		}
	}
	// Work from now on is the new organization's.
	o.costs("2")
	o.must(o.key, "call-actor", `{"actor":"example/scraper","input":{"n":2}}`)
	o.settled()
	o.want("new work", 0, 200, "0")
	if v := o.held(); len(v) != 1 || v[0]["held_usd"] != "3" {
		t.Errorf("%v", v)
	}
	o.answer(200, false)
	o.corrected("4", 4_000_000)
	o.want("not theirs", 0, 200, "0")
	if v := o.held(); len(v) != 1 || v[0]["held_usd"] != "4" || v[0]["unclear"] != false {
		t.Errorf("%v", v)
	}
}

// Usage that was on the bill at the upgrade waits too.
func TestUnpaidOldUsageWaitsForAnAnswer(t *testing.T) {
	t.Parallel()
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprint(same), func(t *testing.T) {
			t.Parallel()
			o := oldRun(t, "org_child1", "2", "", moved)
			o.want("unclear", 0, 0, "2")
			o.corrected("5", 5_000_000)
			o.want("higher", 0, 0, "2")
			o.answer(200, same)
			paid := map[bool]int64{true: 500, false: 0}[same]
			o.want("answered", 0, paid, "0")
			o.corrected("6", 6_000_000)
			o.want("higher again", 0, paid+map[bool]int64{true: 100, false: 0}[same], "0")
		})
	}
	// The same on an account without an organization.
	o := oldRun(t, "org_child1", "2", "", cleared)
	o.link(409, "org_child2", "Attention page")
	o.want("unclear", 0, 0, "2")
}

// Who paid for a run is the one whose run it was.
func TestPaymentProvesWhoseRunItWas(t *testing.T) {
	t.Parallel()
	o := oldRun(t, "org_child1", "2", "paid", cleared)
	o.corrected("4", 4_000_000)
	o.link(409, "org_child2", "Add another account")
	o.want("cleared", 200, 0, "0")
	o.link(200, "org_child1", "")
	o.want("back again", 400, 0, "0")

	o = oldRun(t, "org_child1", "2", "paid", moved)
	o.corrected("1", 1_000_000)
	o.want("moved, then lower", 200, 0, "0")
	o.corrected("4", 4_000_000)
	o.want("moved, then higher", 200, 0, "0")
	if v := o.held(); len(v) != 1 || v[0]["payer_org_id"] != "org_child1" || v[0]["held_usd"] != "2" {
		t.Errorf("%v", v)
	}

	// Other edits of an account that paid change nothing.
	o = oldRun(t, "org_child1", "2", "paid", renamed)
	o.corrected("4", 4_000_000)
	o.want("renamed", 400, 0, "0")
	if v := o.held(); len(v) != 0 {
		t.Errorf("%v", v)
	}
}

// Accounts that nobody edited after the run have only one possible history.
func TestOldAccountsThatNeverChanged(t *testing.T) {
	t.Parallel()
	o := oldRun(t, "", "2", "", "SELECT 1")
	o.link(200, "org_child2", "")
	o.want("first organization", 0, 200, "0")
	o.corrected("4", 4_000_000)
	o.want("higher", 0, 400, "0")
	o.corrected("3", 3_000_000)
	o.want("lower", 0, 400, "-1")

	o = oldRun(t, "org_child1", "0", "", "SELECT 1")
	o.corrected("3", 3_000_000)
	o.want("free, then higher", 300, 0, "0")

	// An edit that was none of this takes one answer.
	o = oldRun(t, "", "2", "", renamed)
	o.link(409, "org_child1", "Attention page")
	o.corrected("4", 4_000_000)
	o.answer(200, true)
	o.link(200, "org_child1", "")
	o.want("answered", 400, 0, "0")
}
