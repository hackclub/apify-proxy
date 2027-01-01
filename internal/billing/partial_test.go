package billing

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
)

// answerRaw sends a 201 with a body made from what HCB would have said.
func (e *env) answerRaw(body func(v map[string]any) string) {
	e.fake.Change(func() {
		e.fake.AfterTransfer = func(w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, body(e.fake.Describe(e.fake.Latest())))
			return true
		}
	})
}

func encode(v map[string]any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// conflicts are fields that contradict the payment, whatever else is missing.
var conflicts = map[string]func(v map[string]any){
	"wrong recipient":               func(v map[string]any) { v["to"] = org("org_child2") },
	"wrong recipient, ID only":      func(v map[string]any) { v["to"] = map[string]any{"id": "org_child2"} },
	"wrong recipient, slug only":    func(v map[string]any) { v["to"] = map[string]any{"slug": "elsewhere"} },
	"wrong recipient, odd name":     func(v map[string]any) { v["to"] = map[string]any{"name": 7, "id": "org_child2"} },
	"wrong recipient as plain text": func(v map[string]any) { v["to"] = "org_child2" },
	"wrong sender":                  func(v map[string]any) { v["from"] = org("org_child2") },
	"wrong amount":                  func(v map[string]any) { v["amount_cents"] = 501 },
	"no money":                      func(v map[string]any) { v["amount_cents"] = 0 },
	"wrong amount as text":          func(v map[string]any) { v["amount_cents"] = "501" },
	"broken amount":                 func(v map[string]any) { v["amount_cents"] = 500.5 },
	"another marker":                func(v map[string]any) { v["reason"] = "Apify usage something-else" },
	"unfamiliar status":             func(v map[string]any) { v["status"] = "scheduled" },
	"status of another type":        func(v map[string]any) { v["status"] = 5 },
}

// damage makes an answer incomplete.
var damage = map[string]func(v map[string]any) string{
	"no id":     func(v map[string]any) string { delete(v, "id"); return encode(v) },
	"null id":   func(v map[string]any) string { v["id"] = nil; return encode(v) },
	"number id": func(v map[string]any) string { v["id"] = 12; return encode(v) },
	"no status": func(v map[string]any) string { delete(v, "status"); return encode(v) },
	"neither":   func(v map[string]any) string { delete(v, "id"); delete(v, "status"); return encode(v) },
	"odd unrelated fields": func(v map[string]any) string {
		delete(v, "id")
		v["memo"], v["incoming_transaction_id"], v["extra"] = []int{1}, 9, map[string]any{"to": 1}
		return encode(v)
	},
	"cut off after the fields": func(v map[string]any) string {
		s := encode(v)
		return s[:len(s)-1] + `,"zzz":"cut`
	},
	"junk after the answer": func(v map[string]any) string { return encode(v) + "<html>" },
}

func TestConflictInAnIncompleteAnswerIsHeld(t *testing.T) {
	for what, edit := range conflicts {
		for how, body := range damage {
			if (what == "unfamiliar status" || what == "status of another type") && (how == "no status" || how == "neither") {
				continue // the conflict itself is gone
			}
			t.Run(what+"/"+how, func(t *testing.T) {
				e := newEnv(t)
				a := e.ready(5_000_000)
				e.answerRaw(func(v map[string]any) string { edit(v); return body(v) })
				e.sweep()
				e.divert()
				e.fake.Change(func() { e.fake.AfterTransfer = nil })
				e.wantHeld(a)
			})
		}
	}
}

// Without a conflict an incomplete answer is a lost one: no credit for it, and
// the ledger decides.
func TestIncompleteAnswerWithoutAConflictIsLost(t *testing.T) {
	bodies := map[string]func(v map[string]any) string{
		"empty":         func(map[string]any) string { return "" },
		"null":          func(map[string]any) string { return "null" },
		"list":          func(map[string]any) string { return "[]" },
		"not json":      func(map[string]any) string { return "<html>" },
		"empty object":  func(map[string]any) string { return "{}" },
		"cut in a word": func(map[string]any) string { return `{"id":"xf` },
		"nulls": func(map[string]any) string {
			return `{"id":null,"status":null,"to":null,"from":null,"reason":null,"amount_cents":null}`
		},
		"empty values": func(map[string]any) string { return `{"id":"","status":"","to":{},"from":{"id":""},"reason":""}` },
		"no id or recipient": func(v map[string]any) string {
			delete(v, "id")
			delete(v, "to")
			return encode(v)
		},
		"rejected without an id": func(v map[string]any) string { delete(v, "id"); v["status"] = "rejected"; return encode(v) },
		"review without an id":   func(v map[string]any) string { delete(v, "id"); v["status"] = "pending"; return encode(v) },
		"right amount as text": func(v map[string]any) string {
			delete(v, "id")
			v["amount_cents"] = strconv.Itoa(500)
			return encode(v)
		},
	}
	for name, body := range damage {
		bodies[name] = body
	}
	for name, body := range bodies {
		for _, happened := range []bool{true, false} {
			t.Run(name+"/"+strconv.FormatBool(happened), func(t *testing.T) {
				e := newEnv(t)
				a := e.ready(5_000_000)
				e.answerRaw(body)
				e.sweep()
				e.fake.Change(func() { e.fake.AfterTransfer = nil })
				e.wantState(StateUnknown)
				e.wantBalance(a, 5_000_000)
				if m := e.text("SELECT mismatch FROM hcb_transfers"); m != "" {
					t.Errorf("mismatch %q", m)
				}
				if !happened {
					e.fake.Edit(func(x *fakehcb.Transfer) { x.Status = "rejected" })
				}
				e.age(5 * time.Hour)
				e.reconcile()
				posts := 1
				if !happened {
					e.wantState(StateFailed)
					e.sweep()
					posts = 2
				}
				e.wantState(StateCompleted)
				e.wantBalance(a, 0)
				if n := e.fake.Posts(); n != posts {
					t.Errorf("sent %d times, want %d", n, posts)
				}
			})
		}
	}
}

func TestConflictSurvivesAConnectionThatBreaks(t *testing.T) {
	e := newEnv(t)
	a := e.ready(5_000_000)
	e.fake.Change(func() {
		e.fake.AfterTransfer = func(w http.ResponseWriter) bool {
			v := e.fake.Describe(e.fake.Latest())
			v["to"] = org("org_child2")
			s := encode(v)
			w.Header().Set("Content-Length", strconv.Itoa(len(s)+50))
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, s)
			return true
		}
	})
	e.sweep()
	e.divert()
	e.fake.Change(func() { e.fake.AfterTransfer = nil })
	e.wantHeld(a)
}
