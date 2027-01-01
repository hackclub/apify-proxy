package billing

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

// row is a ledger line without a transfer.
func row(id string, age time.Duration) string {
	return fmt.Sprintf(`{"id":%q,"date":%q,"pending":false}`, id, time.Now().Add(-age).UTC().Format(time.DateOnly))
}

// ledger answers the pages of a ledger in turn, and the last one again.
func (e *env) pages(pages ...string) {
	n := 0
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/transactions") {
				return false
			}
			_, _ = w.Write([]byte(pages[min(n, len(pages)-1)]))
			n++
			return true
		}
	})
}

// A lost transfer may only be sent again when a complete ledger lacks it.
func TestIncompleteLedgerIsNoEvidence(t *testing.T) {
	transfer := func(body string) string {
		return `{"total_count":1,"has_more":false,"data":[{"id":"a","date":"2026-01-01","pending":true,"transfer":` + body + `}]}`
	}
	for name, pages := range map[string][]string{
		"null row":                  {`{"total_count":1,"has_more":false,"data":[null]}`},
		"null row, wrong total":     {`{"total_count":2,"has_more":false,"data":[null]}`},
		"row without an id":         {`{"total_count":1,"has_more":false,"data":[{"date":"2026-01-01"}]}`},
		"no total":                  {`{"has_more":false,"data":[]}`},
		"negative total":            {`{"total_count":-1,"has_more":false,"data":[]}`},
		"fewer rows than total":     {`{"total_count":2,"has_more":false,"data":[` + row("a", 0) + `]}`},
		"more rows than total":      {`{"total_count":1,"has_more":false,"data":[` + row("a", 0) + `,` + row("b", 0) + `]}`},
		"more, but total reached":   {`{"total_count":1,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":1,"has_more":false,"data":[]}`},
		"repeated row":              {`{"total_count":2,"has_more":false,"data":[` + row("a", 0) + `,` + row("a", 0) + `]}`},
		"repeated page":             {`{"total_count":2,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":2,"has_more":false,"data":[` + row("a", 0) + `]}`},
		"empty page before the end": {`{"total_count":2,"has_more":true,"data":[]}`},
		"short second page":         {`{"total_count":3,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":3,"has_more":false,"data":[` + row("b", 0) + `]}`},
		"shrinking total":           {`{"total_count":3,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":2,"has_more":false,"data":[` + row("b", 0) + `]}`},
		"shrinking, then growing":   {`{"total_count":4,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":3,"has_more":true,"data":[` + row("b", 0) + `]}`, `{"total_count":4,"has_more":true,"data":[` + row("c", 0) + `]}`, `{"total_count":4,"has_more":false,"data":[` + row("d", 0) + `]}`},
		"shrinking at an old row":   {`{"total_count":9,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":8,"has_more":true,"data":[` + row("b", 300*24*time.Hour) + `]}`},
		"shrinking after growing":   {`{"total_count":2,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":4,"has_more":true,"data":[` + row("b", 0) + `]}`, `{"total_count":3,"has_more":false,"data":[` + row("c", 0) + `]}`},
		"old row, wrong total":      {`{"total_count":5,"has_more":false,"data":[` + row("a", 300*24*time.Hour) + `]}`},
		"empty transfer":            {transfer(`{}`)},
		"transfer without parties":  {transfer(`{"id":"x","status":"completed","amount_cents":500,"reason":"r"}`)},
		"transfer without amount":   {transfer(`{"id":"x","status":"completed","reason":"r","from":{"id":"org_child1"},"to":{"id":"org_parent"}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.fake.Change(func() { e.fake.AfterTransfer = lost("dropped") })
			e.sweep()
			e.fake.Change(func() { e.fake.AfterTransfer = nil })
			e.age(5 * time.Hour)
			e.pages(pages...)
			if err := e.Reconcile(e.ctx); err == nil {
				t.Error("accepted as a complete ledger")
			}
			if s := e.state(); s != StateUnknown+"!" {
				t.Errorf("state %s", s)
			}
			e.sweep()
			if n := e.fake.Posts(); n != 1 {
				t.Errorf("sent %d times", n)
			}
			// A complete ledger settles it.
			e.onTransfer(nil)
			e.reconcile()
			e.wantState(StateCompleted)
			e.wantBalance(a, 0)
		})
	}
}

func TestCompleteLedgerProvesAbsence(t *testing.T) {
	old := row("z", 300*24*time.Hour)
	for name, pages := range map[string][]string{
		"empty":                       {`{"total_count":0,"has_more":false,"data":[]}`},
		"one page":                    {`{"total_count":2,"has_more":false,"data":[` + row("a", 0) + `,` + row("b", 0) + `]}`},
		"two pages":                   {`{"total_count":2,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":2,"has_more":false,"data":[` + row("b", 0) + `]}`},
		"growing while it is read":    {`{"total_count":2,"has_more":true,"data":[` + row("a", 0) + `]}`, `{"total_count":3,"has_more":true,"data":[` + row("b", 0) + `]}`, `{"total_count":3,"has_more":false,"data":[` + row("c", 0) + `]}`},
		"stops at lines that are old": {`{"total_count":900,"has_more":true,"data":[` + row("a", 0) + `,` + old + `]}`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.ready(5_000_000)
			e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 504, "timeout") })
			e.sweep()
			e.age(5 * time.Hour)
			e.pages(pages...)
			e.reconcile()
			e.wantState(StateFailed)
		})
	}
}

// answer edits what HCB says about a transfer that it just made.
func (e *env) answer(edit func(map[string]any)) {
	e.fake.Change(func() {
		e.fake.AfterTransfer = func(w http.ResponseWriter) bool {
			v := e.fake.Describe(e.fake.Latest())
			edit(v)
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(v)
			return true
		}
	})
}

func org(id string) map[string]any { return map[string]any{"id": id, "slug": id + "-slug"} }

// wrongAnswers are successful answers that do not describe the payment.
var wrongAnswers = map[string]func(map[string]any){
	"wrong recipient":   func(v map[string]any) { v["to"] = org("org_child2") },
	"no recipient":      func(v map[string]any) { delete(v, "to") },
	"wrong sender":      func(v map[string]any) { v["from"] = org("org_child2") },
	"no sender":         func(v map[string]any) { delete(v, "from") },
	"wrong amount":      func(v map[string]any) { v["amount_cents"] = 501 },
	"another marker":    func(v map[string]any) { v["reason"] = "Apify usage something-else" },
	"no marker":         func(v map[string]any) { delete(v, "reason") },
	"unfamiliar status": func(v map[string]any) { v["status"] = "scheduled" },
	"review without a transaction": func(v map[string]any) {
		v["status"] = "pending"
		delete(v, "incoming_transaction_id")
	},
	"rejected, but another transfer": func(v map[string]any) { v["status"], v["to"] = "rejected", org("org_child2") },
}

func TestAnswerMustDescribeThePayment(t *testing.T) {
	for name, edit := range wrongAnswers {

		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.answer(edit)
			e.sweep()
			if s := e.state(); s != StateUnknown+"!" {
				t.Errorf("state %s", s)
			}
			e.wantBalance(a, 5_000_000)
			e.age(48 * time.Hour)
			e.sweep()
			if e.fake.Posts() != 1 {
				t.Error("sent again")
			}
			// The ledger has the right one after all.
			e.reconcile()
			e.wantState(StateCompleted)
			e.wantBalance(a, 0)
		})
	}
}

func TestAnswerThatDescribesThePaymentIsCredited(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"as sent":      func(map[string]any) {},
		"under review": func(v map[string]any) { v["status"] = "pending" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.answer(edit)
			e.sweep()
			e.wantState(StateCompleted)
			e.wantBalance(a, 0)
		})
	}
}

// moveParent makes another organization the parent, with its own reader.
func (e *env) moveParent() {
	e.t.Helper()
	e.ParentOrg = "org_child2"
	e.must(e.link(PurposeLedger, "", "owner"))
}

func TestLostPaymentIsFoundAfterTheParentChanges(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() { e.fake.AfterTransfer = lost("dropped") })
	e.sweep()
	e.fake.Change(func() { e.fake.AfterTransfer = nil })
	e.moveParent()
	e.age(5 * time.Hour)
	e.reconcile()
	e.sweep()
	if n := e.fake.Posts(); n != 1 {
		t.Errorf("sent %d times", n)
	}
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

func TestAbsentPaymentGoesToTheNewParent(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.onTransfer(func(w http.ResponseWriter) { fakehcb.Fail(w, 504, "timeout") })
	e.sweep()
	e.onTransfer(nil)
	e.moveParent()
	e.age(5 * time.Hour)
	e.reconcile()
	e.wantState(StateFailed)
	e.sweep()
	if x := e.fake.Transfers(); len(x) != 1 || x[0].To != "org_child2" {
		t.Errorf("%+v", x)
	}
	e.wantBalance(a, 0)
}

func TestOldParentThatCannotBeReadHoldsThePayment(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	e.fake.Change(func() { e.fake.AfterTransfer = lost("dropped") })
	e.sweep()
	e.exec("UPDATE hcb_connections SET status = 'removed' WHERE purpose = 'ledger'")
	e.moveParent()
	e.age(5 * time.Hour)
	e.reconcile()
	e.wantState(StateUnknown + "!")
	e.sweep()
	if n := e.fake.Posts(); n != 1 {
		t.Errorf("sent %d times", n)
	}
}

func TestReviewIsFollowedAtTheOldParent(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() { e.fake.Status = "pending" })
	e.sweep()
	e.moveParent()
	e.fake.Edit(func(x *fakehcb.Transfer) { x.Status = "rejected" })
	e.reconcile()
	e.wantState(StateFailed + "!")
	e.wantBalance(a, 5_000_000)
}

func TestReviewOfAnotherTransferChangesNothing(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() { e.fake.Status = "pending" })
	e.sweep()
	e.fake.Edit(func(x *fakehcb.Transfer) { x.Status, x.To, x.From = "rejected", "org_parent", "org_child2" })
	if err := e.Reconcile(e.ctx); err == nil {
		t.Error("a review of another transfer was accepted")
	}
	e.wantState(StateCompleted)
	e.wantBalance(a, 0)
}

func TestLedgerMismatchesAreHeld(t *testing.T) {
	for name, edit := range map[string]func(*fakehcb.Transfer){
		"another recipient": func(x *fakehcb.Transfer) { x.From, x.To = "org_parent", "org_child1" },
		"odd status":        func(x *fakehcb.Transfer) { x.Status = "scheduled" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a := e.ready(5_000_000)
			e.fake.Change(func() { e.fake.AfterTransfer = lost("dropped") })
			e.sweep()
			e.fake.Edit(edit)
			e.age(5 * time.Hour)
			e.reconcile()
			e.wantState(StateUnknown + "!")
			e.wantBalance(a, 5_000_000)
		})
	}
}
