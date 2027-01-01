package config

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"
)

func valid() map[string]string {
	return map[string]string{
		"DATABASE_URL":         "postgres://app:dbsecret@localhost/app",
		"PUBLIC_URL":           "https://proxy.example.com",
		"APIFY_TOKEN":          "apify_example_token",
		"TOKEN_ENCRYPTION_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"ADMIN_USERNAME":       "operator",
		"ADMIN_PASSWORD":       "correct-horse-battery",
		"HCB_CLIENT_ID":        "client-example",
		"HCB_CLIENT_SECRET":    "client-secret-example",
		"HCB_PARENT_ORG_ID":    "org_example",
	}
}

func load(m map[string]string) (*Config, error) {
	return Load(func(k string) string { return m[k] })
}

func TestDefaults(t *testing.T) {
	c, err := load(valid())
	if err != nil {
		t.Fatal(err)
	}
	if !c.BillingEnabled {
		t.Error("billing must be on by default")
	}
	if !c.TokenRequestsEnabled || c.ApifyMCPURL != "https://mcp.apify.com" || len(c.MCPAllowedOrigins) != 0 {
		t.Errorf("%+v", c)
	}
	if c.CacheDefaultTTL != 24*time.Hour || c.SyncTimeout != 300*time.Second || c.ReconcileWindow != 2*time.Hour {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if len(c.SettleDelays) != 3 || c.SettleDelays[0] != 10*time.Second || c.SettleDelays[2] != 24*time.Hour {
		t.Errorf("settle delays = %v", c.SettleDelays)
	}
	if c.DefaultRunMaxMicros != 5_000_000 {
		t.Errorf("run max = %d", c.DefaultRunMaxMicros)
	}
	if c.RunReserveMicros != 200_000 || c.MaxOpenRunsPerKey != 25 || c.MaxOpenRunsPerAccount != 100 {
		t.Errorf("reserve %d, open runs %d and %d", c.RunReserveMicros, c.MaxOpenRunsPerKey, c.MaxOpenRunsPerAccount)
	}
	if c.AllowFullPermissionActors {
		t.Error("full permission actors must be off by default")
	}
	if c.MigrateOnStart {
		t.Error("migrations on start must be off by default")
	}
}

func TestMissingRequired(t *testing.T) {
	for _, key := range []string{"DATABASE_URL", "PUBLIC_URL", "APIFY_TOKEN", "TOKEN_ENCRYPTION_KEY", "ADMIN_USERNAME", "ADMIN_PASSWORD"} {
		t.Run(key, func(t *testing.T) {
			m := valid()
			delete(m, key)
			if _, err := load(m); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("want an error naming %s, got %v", key, err)
			}
			m[key] = "   "
			if _, err := load(m); err == nil {
				t.Errorf("blank %s accepted", key)
			}
		})
	}
}

func TestRejectsUnsafeValues(t *testing.T) {
	cases := map[string]string{
		"ADMIN_PASSWORD":          "admin",
		"TOKEN_ENCRYPTION_KEY":    base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"PUBLIC_URL":              "http://proxy.example.com",
		"APIFY_BASE_URL":          "http://api.example.com",
		"CACHE_DEFAULT_TTL":       "-1h",
		"BILLING_MIN_CENTS":       "0",
		"BILLING_ENABLED":         "maybe",
		"SETTLE_DELAYS":           "1h,10s",
		"DEFAULT_RUN_MAX_USD":     "-5",
		"DEFAULT_SPEND_LIMIT_USD": "1e999999999",
		"PORT":                    "99999",
	}
	for key, value := range cases {
		t.Run(key, func(t *testing.T) {
			m := valid()
			m[key] = value
			if _, err := load(m); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("want an error naming %s, got %v", key, err)
			}
		})
	}
}

func TestReserveAndOpenRuns(t *testing.T) {
	m := valid()
	m["RUN_RESERVE_USD_PER_GB_HOUR"], m["MAX_OPEN_RUNS_PER_KEY"], m["MAX_OPEN_RUNS_PER_ACCOUNT"] = "0.35", "0", "7"
	if c, err := load(m); err != nil || c == nil || c.RunReserveMicros != 350_000 || c.MaxOpenRunsPerKey != 0 || c.MaxOpenRunsPerAccount != 7 {
		t.Errorf("%+v %v", c, err)
	}
	for key, bad := range map[string][]string{
		"RUN_RESERVE_USD_PER_GB_HOUR": {"0", "-1", "0.0000001", "abc", "1e12"},
		"MAX_OPEN_RUNS_PER_KEY":       {"-1", "1.5", "many", "99999999999999999999"},
		"MAX_OPEN_RUNS_PER_ACCOUNT":   {"-1", "1.5"},
	} {
		for _, v := range bad {
			m := valid()
			m[key] = v
			if _, err := load(m); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s=%s: %v", key, v, err)
			}
		}
	}
}

func TestSecretsIncludeEncryptionKey(t *testing.T) {
	m := valid()
	c, err := load(m)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(c.Secrets(), m["TOKEN_ENCRYPTION_KEY"]) {
		t.Error("encryption key missing from log redaction")
	}
}

func TestErrorsNeverEchoSecrets(t *testing.T) {
	m := valid()
	m["TOKEN_ENCRYPTION_KEY"] = "not-a-valid-key-SECRET"
	m["ADMIN_PASSWORD"] = "shortpw"
	_, err := load(m)
	if err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "shortpw") {
		t.Errorf("error echoes a secret: %v", err)
	}
}

func TestBillingIsOnUnlessTurnedOff(t *testing.T) {
	for value, want := range map[string]bool{"": true, "  ": true, "true": true, "1": true, "false": false, "0": false} {
		m := valid()
		m["BILLING_ENABLED"] = value
		if c, err := load(m); err != nil || c.BillingEnabled != want {
			t.Errorf("%q: %v", value, err)
		}
	}
}

func TestBillingNeedsHCBSettings(t *testing.T) {
	for _, value := range []string{"", "true"} {
		m := valid()
		m["BILLING_ENABLED"] = value
		for _, key := range []string{"HCB_CLIENT_ID", "HCB_CLIENT_SECRET", "HCB_PARENT_ORG_ID"} {
			old := m[key]
			delete(m, key)
			if _, err := load(m); err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "BILLING_ENABLED=false") {
				t.Errorf("want an error naming %s, got %v", key, err)
			}
			m[key] = old
		}
	}
	m := valid()
	m["BILLING_ENABLED"] = "false"
	delete(m, "HCB_CLIENT_ID")
	delete(m, "HCB_CLIENT_SECRET")
	delete(m, "HCB_PARENT_ORG_ID")
	if _, err := load(m); err != nil {
		t.Error(err)
	}
}

func TestOrigins(t *testing.T) {
	m := valid()
	m["MCP_ALLOWED_ORIGINS"] = "https://app.example.com, http://localhost:6274"
	if c, err := load(m); err != nil || len(c.MCPAllowedOrigins) != 2 {
		t.Errorf("%v", err)
	}
	for _, bad := range []string{"*", "app.example.com", "https://app.example.com/", "https://u@app.example.com", "null"} {
		m["MCP_ALLOWED_ORIGINS"] = bad
		if _, err := load(m); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMigrateOnStart(t *testing.T) {
	m := valid()
	m["MIGRATE_ON_START"] = "true"
	if c, err := load(m); err != nil || !c.MigrateOnStart {
		t.Errorf("%+v %v", c, err)
	}
	m["MIGRATE_ON_START"] = "sometimes"
	if _, err := load(m); err == nil {
		t.Error("nonsense accepted")
	}
}
