package billing

import (
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/fakehcb"
	"github.com/hackclub/apify-proxy/internal/hcb"
)

// request makes a token request to sign in for.
func (e *env) request(secret string) string {
	e.t.Helper()
	return e.text("INSERT INTO token_requests (claim_hash, name, max_spend_micros, expires_at) VALUES (sha256($1), 'example', 1000000, now() + interval '1 hour') RETURNING id::text", []byte(secret))
}

// authorize opens the page as a user and returns what comes back.
func (e *env) authorize(page, user string) (state, code string) {
	e.t.Helper()
	u, err := url.Parse(e.fake.Authorize(page, user))
	if err != nil || u == nil {
		e.t.Fatal(err)
	}
	return u.Query().Get("state"), u.Query().Get("code")
}

func (e *env) signIn(request, user string) (string, *Session) {
	e.t.Helper()
	cookie, page, err := e.StartSession(e.ctx, request)
	e.must(err)
	state, code := e.authorize(page, user)
	fresh, s, err := e.FinishSession(e.ctx, state, code, cookie)
	if err != nil || s == nil {
		e.t.Fatal(err)
	}
	return fresh, s
}

func TestSessionListsAndConnectsOrganizations(t *testing.T) {
	e := newEnv(t)
	e.fake.AddOrg(fakehcb.Org{ID: "org_ice", Slug: "ice", Name: "Frozen Example", Frozen: true}, "owner", fakehcb.Manager)
	e.fake.AddOrg(fakehcb.Org{ID: "org_read", Slug: "read", Name: "Reader Example"}, "owner", fakehcb.Reader)
	cookie, _ := e.signIn("", "owner")
	s, err := e.Session(e.ctx, cookie, "")
	e.must(err)
	all, err := e.Organizations(e.ctx, s)
	e.must(err)
	got := map[string]string{}
	for _, m := range all {
		got[m.ID] = m.Problem
	}
	if len(got) != 4 || got["org_child1"] != "" || got["org_ice"] != hcb.Frozen || got["org_read"] != hcb.NotManager {
		t.Fatalf("%v", got)
	}
	for _, id := range []string{"org_ice", "org_read", "org_parent", "", "child-one"} {
		if _, err := e.Payer(e.ctx, s, id); !errors.Is(err, ErrCannotPay) {
			t.Errorf("%q: %v", id, err)
		}
	}
	a := e.account("Alpha", "org_child1", 5_000_000)
	org, err := e.Payer(e.ctx, s, "org_child1")
	e.must(err)
	e.must(e.Store.InTx(e.ctx, func(tx pgx.Tx) error { return e.Connect(e.ctx, tx, s, org, "") }))
	// The choice pays at once, with no second sign-in.
	e.sweep()
	if n := len(e.fake.Transfers()); n != 1 || e.num("SELECT sum(amount_micros) FROM ledger_entries WHERE account_id = $1", a) != 0 {
		t.Errorf("%d transfers", n)
	}
	// Signing out keeps what pays.
	e.must(e.EndSession(e.ctx, s))
	if e.Working(e.ctx, "org_child1") == "" {
		t.Error("nothing pays any more")
	}
	if s, err := e.Session(e.ctx, cookie, ""); s != nil || err != nil {
		t.Errorf("signed out: %v %v", s, err)
	}
}

func TestParentCannotPayItself(t *testing.T) {
	e := newEnv(t)
	_, s := e.signIn("", "service")
	if _, err := e.Payer(e.ctx, s, "org_parent"); !errors.Is(err, ErrCannotPay) {
		t.Error(err)
	}
}

func TestRoleIsCheckedAgain(t *testing.T) {
	e := newEnv(t)
	_, s := e.signIn("", "owner")
	if _, err := e.Organizations(e.ctx, s); err != nil {
		t.Fatal(err)
	}
	e.fake.SetRole("owner", "org_child1", fakehcb.Member)
	if _, err := e.Payer(e.ctx, s, "org_child1"); !errors.Is(err, ErrCannotPay) {
		t.Error(err)
	}
}

func TestSignInBelongsToOneBrowser(t *testing.T) {
	e := newEnv(t)
	r := e.request("one")
	cookie, page, err := e.StartSession(e.ctx, r)
	e.must(err)
	other, _, err := e.StartSession(e.ctx, r)
	e.must(err)
	state, code := e.authorize(page, "owner")
	// A link that somebody else opened does not sign this browser in, and the
	// other way round.
	for _, bad := range []string{"", "forged", other} {
		if _, _, err := e.FinishSession(e.ctx, state, code, bad); !errors.Is(err, ErrBadState) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	fresh, _, err := e.FinishSession(e.ctx, state, code, cookie)
	e.must(err)
	if _, _, err := e.FinishSession(e.ctx, state, code, fresh); !errors.Is(err, ErrBadState) {
		t.Errorf("state used twice: %v", err)
	}
	for name, c := range map[string][2]string{"old cookie": {cookie, r}, "another request": {fresh, e.request("two")}, "the admin site": {fresh, ""}} {
		if s, err := e.Session(e.ctx, c[0], c[1]); s != nil || err != nil {
			t.Errorf("%s: %v %v", name, s, err)
		}
	}
	if s, err := e.Session(e.ctx, fresh, r); err != nil || !s.SignedIn() {
		t.Errorf("%v %v", s, err)
	}
	// The flow that links an account does not accept it either.
	_, page, err = e.StartSession(e.ctx, "")
	e.must(err)
	state, code = e.authorize(page, "owner")
	if _, err := e.FinishLink(e.ctx, state, code, ""); !errors.Is(err, ErrBadState) {
		t.Error(err)
	}
}

func TestCodeNeedsTheVerifier(t *testing.T) {
	e := newEnv(t)
	cookie, page, err := e.StartSession(e.ctx, "")
	e.must(err)
	_, other, err := e.StartSession(e.ctx, "")
	e.must(err)
	state, _ := e.authorize(page, "owner")
	_, stolen := e.authorize(other, "nobody")
	if _, _, err := e.FinishSession(e.ctx, state, stolen, cookie); err == nil {
		t.Error("a code from another sign-in was accepted")
	}
}

func TestExpiredSession(t *testing.T) {
	e := newEnv(t)
	cookie, s := e.signIn("", "owner")
	org, err := e.Payer(e.ctx, s, "org_child1")
	e.must(err)
	e.exec("UPDATE hcb_sessions SET expires_at = now() - interval '1 second'")
	if got, err := e.Session(e.ctx, cookie, ""); got != nil || err != nil {
		t.Errorf("%v %v", got, err)
	}
	err = e.Store.InTx(e.ctx, func(tx pgx.Tx) error { return e.Connect(e.ctx, tx, s, org, "") })
	if !errors.Is(err, ErrSignedOut) {
		t.Error(err)
	}
	e.must(e.CleanUp(e.ctx))
	if n := e.num("SELECT count(*) FROM hcb_sessions") + e.num("SELECT count(*) FROM hcb_connections WHERE status <> 'removed' OR length(access_token) > 0"); n != 0 {
		t.Errorf("%d left", n)
	}
}

func TestRevokedSignIn(t *testing.T) {
	e := newEnv(t)
	_, s := e.signIn("", "owner")
	e.fake.RevokeAll()
	if _, err := e.Organizations(e.ctx, s); !errors.Is(err, ErrSignedOut) {
		t.Error(err)
	}
}

func TestConnectKeepsAWorkingConnection(t *testing.T) {
	e := newEnv(t)
	e.account("Alpha", "org_child1", 0)
	e.must(e.link(PurposeTransfer, e.text("SELECT id::text FROM accounts"), "owner"))
	old := e.text("SELECT id::text FROM hcb_connections")
	_, s := e.signIn(e.request("one"), "owner")
	connect := func(keep string) string {
		org := &hcb.Org{ID: "org_child1", Slug: "child-one", Name: "Child One"}
		e.must(e.Store.InTx(e.ctx, func(tx pgx.Tx) error { return e.Connect(e.ctx, tx, s, org, keep) }))
		if n := e.num("SELECT count(*) FROM hcb_connection_orgs WHERE org_id = 'org_child1'"); n != 1 {
			t.Errorf("%d connections", n)
		}
		return e.text("SELECT connection_id::text FROM hcb_connection_orgs WHERE org_id = 'org_child1'")
	}
	if got := e.Working(e.ctx, "org_child1"); got != old || connect(got) != old {
		t.Error("the working connection was replaced")
	}
	// It may have stopped working since the check.
	e.exec("UPDATE hcb_connections SET status = 'invalid' WHERE id = $1", old)
	if connect(old) == old {
		t.Error("the broken connection stayed")
	}
	if e.text("SELECT status FROM hcb_connections WHERE id = $1", old) != "removed" {
		t.Error("the old connection still has tokens")
	}
}

// A connection that HCB no longer lets pay is not kept for a new choice.
func TestWorkingConnectionIsCheckedAtHCB(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 0)
	if got := e.Working(e.ctx, "org_child1"); got != "" {
		t.Error(got)
	}
	e.must(e.link(PurposeTransfer, a, "owner"))
	if e.Working(e.ctx, "org_child1") == "" {
		t.Error("a manager's connection does not count")
	}
	e.fake.SetRole("owner", "org_child1", fakehcb.Reader)
	if e.Working(e.ctx, "org_child1") != "" {
		t.Error("a reader's connection counts")
	}
	e.fake.Change(func() { e.fake.Admins = map[string]bool{"owner": true} })
	if e.Working(e.ctx, "org_child1") != "" {
		t.Error("a reader's connection counts because they work at HCB")
	}
	e.fake.SetRole("owner", "org_child1", fakehcb.Manager)
	e.fake.RevokeAll()
	if e.Working(e.ctx, "org_child1") != "" {
		t.Error("a revoked connection counts")
	}
}

func TestBrowserCode(t *testing.T) {
	e := newEnv(t)
	r := e.request("one")
	_, s := e.signIn(r, "owner")
	code, err := e.Code(e.ctx, s)
	e.must(err)
	if len(code) != 9 || e.num("SELECT count(*) FROM hcb_sessions WHERE encode(code, 'escape') LIKE '%' || $1 || '%'", strings.ReplaceAll(code, "-", "")) != 0 {
		t.Fatalf("%q", code)
	}
	typed := strings.ToLower(" " + strings.Replace(code, "-", " ", 1))
	if got, err := e.CodeSession(e.ctx, r, typed); err != nil || got.ID != s.ID || !got.SignedIn() {
		t.Errorf("%v %v", got, err)
	}
	if _, err := e.CodeSession(e.ctx, e.request("two"), code); !errors.Is(err, ErrBadCode) {
		t.Errorf("the code works for another request: %v", err)
	}
	// Parallel guesses do not get more tries.
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := e.CodeSession(e.ctx, r, "AAAA-AAAA"); !errors.Is(err, ErrBadCode) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := e.num("SELECT code_failures FROM hcb_sessions WHERE id = $1", s.ID); n != maxCodeFailures {
		t.Errorf("%d failures", n)
	}
	if _, err := e.CodeSession(e.ctx, r, code); !errors.Is(err, ErrBadCode) {
		t.Errorf("the code survived: %v", err)
	}
	if code, err := e.Code(e.ctx, s); code != "" || err != nil {
		t.Errorf("%q %v", code, err)
	}
}

func TestSignInNeedsSettings(t *testing.T) {
	e := newEnv(t)
	e.HCB.ClientID = ""
	if _, _, err := e.StartSession(e.ctx, ""); !errors.Is(err, ErrNotConfigured) {
		t.Error(err)
	}
}

func TestUnfinishedSignInsAreBounded(t *testing.T) {
	e := newEnv(t)
	r := e.request("one")
	for range maxOpenSessions + 5 {
		_, _, err := e.StartSession(e.ctx, r)
		e.must(err)
	}
	if n := e.num("SELECT count(*) FROM hcb_sessions"); n != maxOpenSessions {
		t.Errorf("%d", n)
	}
}
