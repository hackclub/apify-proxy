package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hackclub/apify-proxy/internal/auth"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

func TestCredentialAndQuery(t *testing.T) {
	cases := []struct {
		name, target, header string
		key, query           string
		err                  error
	}{
		{"bearer", "/v2/x?limit=1", "Bearer k1", "k1", "limit=1", nil},
		{"bearer is case-insensitive", "/v2/x", "bearer k1", "k1", "", nil},
		{"query", "/v2/x?a=1&token=k2&b=%20", "", "k2", "a=1&b=%20", nil},
		{"header wins and the query token is still removed", "/v2/x?token=k2&b=2", "Bearer k1", "k1", "b=2", nil},
		{"encoded token name", "/v2/x?%74oken=k2&b=2", "", "k2", "b=2", nil},
		{"repeated token", "/v2/x?token=k2&token=k3", "", "k2", "", nil},
		{"none", "/v2/x?b=2", "", "", "b=2", auth.ErrNoCredential},
		{"basic is not accepted", "/v2/x", "Basic abc", "", "", auth.ErrNoCredential},
		{"method override", "/v2/x?method=POST", "Bearer k1", "", "", auth.ErrMethodOverride},
		{"encoded method override", "/v2/x?%6Dethod=POST", "Bearer k1", "", "", auth.ErrMethodOverride},
		{"upper-case method override", "/v2/x?METHOD=POST", "Bearer k1", "", "", auth.ErrMethodOverride},
		{"malformed escape", "/v2/x?a=%zz", "Bearer k1", "", "", auth.ErrBadQuery},
		{"semicolon separator", "/v2/x?a=1;method=POST", "Bearer k1", "", "", auth.ErrBadQuery},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			u, err := r.URL.Parse(c.target)
			if err != nil {
				t.Fatal(err)
			}
			r.URL = u
			if c.header != "" {
				r.Header.Set("Authorization", c.header)
			}
			key, query, err := auth.Credential(r)
			if !errors.Is(err, c.err) {
				t.Fatalf("err = %v, want %v", err, c.err)
			}
			if err == nil && (key != c.key || query != c.query) {
				t.Errorf("key=%q query=%q, want %q %q", key, query, c.key, c.query)
			}
		})
	}
}

func TestAuthenticate(t *testing.T) {
	s, ctx := testdb.New(t), context.Background()
	a, err := s.CreateAccount(ctx, store.NewAccount{Name: "Example", SpendLimitMicros: 1})
	if err != nil {
		t.Fatal(err)
	}
	k, plain, err := s.CreateAPIKey(ctx, a.ID, "ci", nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Authenticate(ctx, plain)
	if err != nil || id.AccountID != a.ID || id.KeyID != k.ID {
		t.Fatalf("%+v %v", id, err)
	}
	if _, err := s.Authenticate(ctx, plain+"x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("wrong key: %v", err)
	}
	var leaked int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM api_keys k WHERE k::text LIKE '%' || $1 || '%'`, plain).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("plaintext key stored (%d rows, %v)", leaked, err)
	}
	if err := s.RevokeAPIKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, plain); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoked key still works: %v", err)
	}
	if _, _, err := s.CreateAPIKey(ctx, "00000000-0000-0000-0000-000000000000", "x", nil); err == nil {
		t.Error("key created for a missing account")
	}
}

func TestCacheTTLPrecedence(t *testing.T) {
	s, ctx := testdb.New(t), context.Background()
	hour, zero := int64(3600), int64(0)
	a, err := s.CreateAccount(ctx, store.NewAccount{Name: "Example", SpendLimitMicros: 1, CacheTTLSeconds: &hour})
	if err != nil {
		t.Fatal(err)
	}
	_, p1, _ := s.CreateAPIKey(ctx, a.ID, "inherits", nil)
	_, p2, _ := s.CreateAPIKey(ctx, a.ID, "overrides", &zero)
	if id, err := s.Authenticate(ctx, p1); err != nil || id.CacheTTLSeconds == nil || *id.CacheTTLSeconds != 3600 {
		t.Errorf("%+v %v", id, err)
	}
	if id, err := s.Authenticate(ctx, p2); err != nil || id.CacheTTLSeconds == nil || *id.CacheTTLSeconds != 0 {
		t.Errorf("%+v %v", id, err)
	}
}
