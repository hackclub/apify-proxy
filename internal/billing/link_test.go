package billing

import (
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestLinkAsksForExactScopes(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 0)
	for p, want := range map[Purpose]string{
		PurposeTransfer: "restricted organizations:read transfers:write transactions:write",
		PurposeLedger:   "restricted organizations:read ledgers:read",
		PurposeService:  "restricted organizations:read transfers:write transactions:write ledgers:read",
	} {
		account := ""
		if p == PurposeTransfer {
			account = a
		}
		l, err := e.StartLink(e.ctx, p, account)
		if err != nil {
			t.Fatal(err)
		}
		raw := l.URL
		if (l.Secret == "") != (p == PurposeTransfer) || (l.Secret != "" && strings.Contains(raw, l.Secret)) {
			t.Errorf("%s: wrong secret", p)
		}
		u, err := url.Parse(raw)
		if err != nil || u == nil {
			t.Fatal(err)
		}
		q := u.Query()
		if q.Get("scope") != want || q.Get("response_type") != "code" || q.Get("redirect_uri") != e.HCB.RedirectURL || len(q.Get("state")) < 32 {
			t.Errorf("%s: %s", p, raw)
		}
		if strings.Contains(raw, e.HCB.ClientSecret) {
			t.Error("client secret in the browser URL")
		}
	}
}

func TestLinkStateWorksOnceAndExpires(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "org_child1", 0)
	start := func() string {
		l, err := e.StartLink(e.ctx, PurposeTransfer, a)
		if err != nil {
			t.Fatal(err)
		}
		_, state, _ := strings.Cut(l.URL, "state=")
		state, _, _ = strings.Cut(state, "&")
		return state
	}
	const scopes = "restricted organizations:read transfers:write transactions:write"
	state := start()
	if _, err := e.FinishLink(e.ctx, state, e.fake.Approve("owner", scopes), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.FinishLink(e.ctx, state, e.fake.Approve("owner", scopes), ""); !errors.Is(err, ErrBadState) {
		t.Errorf("state used twice: %v", err)
	}
	state = start()
	e.exec("UPDATE oauth_states SET expires_at = now() - interval '1 second'")
	if _, err := e.FinishLink(e.ctx, state, e.fake.Approve("owner", scopes), ""); !errors.Is(err, ErrBadState) {
		t.Errorf("expired state: %v", err)
	}
	if _, err := e.FinishLink(e.ctx, "forged", e.fake.Approve("owner", scopes), ""); !errors.Is(err, ErrBadState) {
		t.Errorf("forged state: %v", err)
	}
	if n := e.num("SELECT count(*) FROM oauth_states WHERE encode(state_hash, 'escape') LIKE '%' || $1 || '%'", state); n != 0 {
		t.Error("the state is stored in clear text")
	}
}

func TestLinkNeedsAccessToTheOrganization(t *testing.T) {
	e := newEnv(t)
	a := e.account("Alpha", "child-one", 0)
	if err := e.link(PurposeTransfer, a, "parent"); !errors.Is(err, ErrWrongOrg) {
		t.Errorf("%v", err)
	}
	if err := e.link(PurposeLedger, "", "owner"); !errors.Is(err, ErrWrongOrg) {
		t.Errorf("%v", err)
	}
	if err := e.link(PurposeService, "", "nobody"); !errors.Is(err, ErrWrongOrg) {
		t.Errorf("%v", err)
	}
	if n := e.num("SELECT count(*) FROM hcb_connections"); n != 0 {
		t.Errorf("%d connections stored", n)
	}
	e.must(e.link(PurposeTransfer, a, "owner"))
	if n := e.num("SELECT count(*) FROM hcb_connection_orgs"); n != 1 {
		t.Errorf("the link gives access to %d organizations", n)
	}
	if _, err := e.StartLink(e.ctx, PurposeTransfer, e.account("Orgless", "", 0)); !errors.Is(err, ErrNoOrg) {
		t.Errorf("%v", err)
	}
}

func TestTokensAreEncryptedAndNeverLogged(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	e.fake.ExpireAccess()
	e.sweep()
	for _, s := range []string{"hcb-access", "hcb-refresh", "client-secret"} {
		if e.num("SELECT count(*) FROM hcb_connections c WHERE encode(access_token, 'escape') || encode(refresh_token, 'escape') || c::text LIKE '%' || $1 || '%'", s) != 0 {
			t.Errorf("%s stored in clear text", s)
		}
		if strings.Contains(e.logs.String(), s) {
			t.Errorf("%s in the logs", s)
		}
	}
}

func TestConcurrentUseRefreshesOnce(t *testing.T) {
	e := newEnv(t)
	e.ready(0)
	e.exec("UPDATE hcb_connections SET access_expires_at = now()")
	id := e.text("SELECT id FROM hcb_connections WHERE purpose = 'transfer'")
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]bool{}
	for range 10 {
		wg.Go(func() {
			token, err := e.accessToken(e.ctx, id, "")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			got[token] = true
		})
	}
	wg.Wait()
	if len(got) != 1 || e.fake.Refreshes() != 1 {
		t.Errorf("%d tokens, %d refreshes; a second refresh would use a dead token", len(got), e.fake.Refreshes())
	}
	// The rotated refresh token was saved.
	e.exec("UPDATE hcb_connections SET access_expires_at = now()")
	if _, err := e.accessToken(e.ctx, id, ""); err != nil {
		t.Errorf("second refresh: %v", err)
	}
}

func TestCorruptStoredToken(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	e.exec("UPDATE hcb_connections SET access_token = '\\x00', refresh_token = '\\x0102' WHERE purpose = 'transfer'")
	e.sweep()
	if e.fake.Posts() != 0 || e.num("SELECT count(*) FROM hcb_transfers WHERE state = 'unknown'") != 0 {
		t.Error("a corrupt token led to a transfer")
	}
	if s := e.text("SELECT status FROM hcb_connections WHERE purpose = 'transfer'"); s != "invalid" {
		t.Errorf("connection is %s", s)
	}
}

func TestDisconnect(t *testing.T) {
	e := newEnv(t)
	e.ready(5_000_000)
	e.must(e.Disconnect(e.ctx, e.text("SELECT id FROM hcb_connections WHERE purpose = 'transfer'")))
	e.sweep()
	if e.fake.Posts() != 0 {
		t.Error("a removed connection was used")
	}
}
