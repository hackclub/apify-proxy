package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
)

const waiting1 = runs1 + "?waitForFinish=10"

// follow lets b send the same request while a's run is in flight, ends that
// run with an outcome, and returns b's answer. Later runs succeed at once.
func (e *env) follow(a, b *caller, path string, first fakeapify.Outcome) reply {
	e.t.Helper()
	first.Delay = 400 * time.Millisecond
	if path == runs1 {
		// The async caller must see the run before it finishes.
		first.Delay = -1
	}
	n := 0
	e.fake.Change(func() {
		e.fake.Plan = func(string, []byte) fakeapify.Outcome {
			if n++; n == 1 {
				return first
			}
			return fakeapify.Outcome{Items: `[{"title":"Second"}]`}
		}
	})
	a.wantCache("MISS", runs1, "{}")
	return b.want(201, "POST", path, "{}")
}

func TestFollowerRejectsAUselessResult(t *testing.T) {
	for outcome, o := range map[string]fakeapify.Outcome{
		"empty":      {Items: "[]"},
		"error only": {Items: `[{"error":"blocked"},{"error":"blocked"}]`},
		"failed":     {Status: "FAILED"},
	} {
		for form, path := range map[string]string{"sync": sync1, "waiting": waiting1} {
			t.Run(outcome+" "+form, func(t *testing.T) {
				e := newEnv(t)
				a, b := e.caller("Alpha"), e.caller("Beta")
				r := e.follow(a, b, path, o)
				if r.cache() != "MISS" || r.header.Get("X-Apify-Proxy-Run-Id") == e.upstream(0).ID {
					t.Errorf("cache %q, run %s: %s", r.cache(), r.header.Get("X-Apify-Proxy-Run-Id"), r.body)
				}
				if form == "sync" && !strings.Contains(r.body, "Second") {
					t.Errorf("%s", r.body)
				}
				e.wantRuns(2)
				if n := e.count("SELECT count(*) FROM cache_events"); n != 0 {
					t.Errorf("%d hits counted", n)
				}
				if n := e.count("SELECT count(*) FROM resource_grants"); n != 0 {
					t.Errorf("%d grants", n)
				}
				b.wantAll(404, shared(e.upstream(0)))
			})
		}
	}
}

func TestFollowerSharesAUsefulResult(t *testing.T) {
	for form, path := range map[string]string{"sync": sync1, "waiting": waiting1, "async": runs1} {
		t.Run(form, func(t *testing.T) {
			e := newEnv(t)
			a, b := e.caller("Alpha"), e.caller("Beta")
			r := e.follow(a, b, path, fakeapify.Outcome{Items: `[{"error":"blocked"},{"title":"First"}]`})
			if r.cache() != "HIT" || r.header.Get("X-Apify-Proxy-Run-Id") != e.upstream(0).ID {
				t.Errorf("cache %q", r.cache())
			}
			switch form {
			case "sync":
				if !strings.Contains(r.body, "First") {
					t.Errorf("%s", r.body)
				}
			case "waiting":
				if s := r.data(t)["status"]; s != "SUCCEEDED" {
					t.Errorf("status %v", s)
				}
			case "async":
				// Nobody waited, so the run is handed over as it is.
				if s := r.data(t)["status"]; s != "RUNNING" {
					t.Errorf("status %v", s)
				}
			}
			e.wantRuns(1)
			b.wantAll(200, shared(e.upstream(0)))
			if n := e.count("SELECT count(*) FROM cache_events"); n != 1 {
				t.Errorf("%d hits counted", n)
			}
		})
	}
}

func TestWaitThatEndsFirstSharesTheRunningRun(t *testing.T) {
	e := newEnv(t)
	e.fake.Plan = func(string, []byte) fakeapify.Outcome { return fakeapify.Outcome{Delay: -1} }
	a, b := e.caller("Alpha"), e.caller("Beta")
	a.wantCache("MISS", runs1, "{}")
	start := time.Now()
	r := b.wantCache("HIT", runs1+"?waitForFinish=1", "{}")
	if took := time.Since(start); r.data(t)["status"] != "RUNNING" || took < 900*time.Millisecond || took > 1900*time.Millisecond {
		t.Errorf("%v after %s", r.data(t)["status"], took)
	}
	e.wantRuns(1)
}

func TestFollowerNoticesAChangeWhileItWaits(t *testing.T) {
	e := newEnv(t)
	a, b := e.caller("Alpha"), e.caller("Beta")
	done := make(chan reply, 1)
	e.finishesAfter(-1)
	a.wantCache("MISS", runs1, "{}")
	run := e.upstream(0)
	e.finishesAfter(0)
	go func() { r, _ := b.try("POST", sync1, "{}"); done <- r }()
	e.eventually("the follower waiting for the run", func() bool {
		for _, req := range e.fake.Requests() {
			if req.Path == "/v2/actor-runs/"+run.ID && strings.Contains(req.Query, "waitForFinish=") {
				return true
			}
		}
		return false
	})
	a.want(201, "POST", "/v2/datasets/"+run.Dataset+"/items", `[{"private":1}]`)
	e.fake.Finish(run.ID, "SUCCEEDED", "0.01")
	if r := <-done; r.status != 201 || r.cache() != "MISS" || strings.Contains(r.body, "private") {
		t.Errorf("%d %s %s", r.status, r.cache(), r.body)
	}
	b.wantAll(404, shared(run))
}
