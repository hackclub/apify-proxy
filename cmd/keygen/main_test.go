package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

func TestKeygen(t *testing.T) {
	url := testdb.URL(t)
	env := func(k string) string { return map[string]string{"DATABASE_URL": url}[k] }
	s, err := store.Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if pending, err := s.Pending(t.Context()); err != nil || len(pending) == 0 {
		t.Errorf("a new database has nothing pending: %v %v", pending, err)
	}
	if _, err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.Pending(t.Context()); err != nil || len(pending) != 0 {
		t.Errorf("still pending: %v %v", pending, err)
	}
	a, err := s.CreateAccount(t.Context(), store.NewAccount{Name: "Example Robotics", SpendLimitMicros: 1})
	if err != nil || a == nil {
		t.Fatal(err)
	}
	var out, info bytes.Buffer
	if err := run([]string{"-account", "Example Robotics", "-name", "laptop"}, env, &out, &info); err != nil {
		t.Fatal(err)
	}
	id, err := s.Authenticate(t.Context(), strings.TrimSpace(out.String()))
	if err != nil || id == nil || id.AccountID != a.ID {
		t.Errorf("the printed key does not work: %v", err)
	}
	if err := run([]string{"-account", "Missing", "-name", "x"}, env, &out, &info); err == nil {
		t.Error("key for a missing account")
	}
	if err := run(nil, env, &out, &info); err == nil {
		t.Error("no arguments accepted")
	}
	out.Reset()
	if err := run([]string{"-account", "Example Robotics", "-name", "demo", "-max-usd", "10", "-run-max-usd", "2.5", "-expires-in-hours", "24"}, env, &out, &info); err != nil {
		t.Fatal(err)
	}
	keys, err := s.APIKeys(t.Context(), a.ID)
	if err != nil || len(keys) != 2 || *keys[0].MaxSpendMicros != 10_000_000 || *keys[0].RunMaxMicros != 2_500_000 || keys[0].ExpiresAt == nil || keys[1].MaxSpendMicros != nil {
		t.Errorf("%+v %v", keys, err)
	}
	if err := run([]string{"-account", "Example Robotics", "-name", "demo", "-max-usd", "ten"}, env, &out, &info); err == nil {
		t.Error("nonsense limit accepted")
	}
	out.Reset()
	if err := run([]string{"-encryption-key"}, env, &out, &info); err != nil {
		t.Fatal(err)
	}
	if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out.String())); err != nil || len(b) != 32 {
		t.Errorf("%d bytes, %v", len(b), err)
	}
}
