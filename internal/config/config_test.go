package config

import (
	"encoding/base64"
	"fmt"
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

func TestNetworkSettings(t *testing.T) {
	m := valid()
	c, err := load(m)
	if err != nil || c == nil {
		t.Fatal(err)
	}
	if c.ClientIPHeader != "" || len(c.TrustedProxies) != 0 || c.MaxOpenTokenRequestsPerNetwork != 20 {
		t.Errorf("defaults: %q %v %d", c.ClientIPHeader, c.TrustedProxies, c.MaxOpenTokenRequestsPerNetwork)
	}
	m["CLIENT_IP_HEADER"], m["MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK"] = " cf-connecting-ip ", "0"
	m["TRUSTED_PROXIES"] = " 10.1.2.3/8, 192.0.2.1,, 2001:db8::1/32 ,::1, ::ffff:198.51.100.0/120, ::ffff:203.0.113.7"
	c, err = load(m)
	if err != nil || c == nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(c.TrustedProxies); c.ClientIPHeader != "Cf-Connecting-Ip" || c.MaxOpenTokenRequestsPerNetwork != 0 ||
		got != "[10.0.0.0/8 192.0.2.1/32 2001:db8::/32 ::1/128 198.51.100.0/24 203.0.113.7/32]" {
		t.Errorf("%q %s %d", c.ClientIPHeader, got, c.MaxOpenTokenRequestsPerNetwork)
	}
	for key, bad := range map[string][]string{
		// Trusting everybody is the same as no check.
		"TRUSTED_PROXIES":                     {"proxy.example.com", "10.0.0.0/33", "10.0.0", "10.0.0.1:80", "0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96", "::ffff:0.0.0.0/90", "10.0.0.0/8 192.0.2.1", "fe80::1%eth0", ",", ""},
		"CLIENT_IP_HEADER":                    {"X Forwarded For", "X-Forwarded-For:", "X-Forwarded-For, X-Real-Ip", "Forwarded", "forwarded", "héader", ""},
		"MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK": {"-1", "1.5", "many", "1001"},
	} {
		for _, v := range bad {
			m := valid()
			m["CLIENT_IP_HEADER"], m["TRUSTED_PROXIES"] = "X-Forwarded-For", "10.0.0.0/8"
			m[key] = v
			if _, err := load(m); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s=%q: %v", key, v, err)
			}
		}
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

func TestRunTokenIsOptionalAndSecret(t *testing.T) {
	for value, want := range map[string]string{"": "", " \t\n": "", " apify_example_run_token\n": "apify_example_run_token", "apify_example_token": "apify_example_token"} {
		m := valid()
		if value != "" {
			m["APIFY_RUN_TOKEN"] = value
		}
		c, err := load(m)
		if err != nil || c == nil {
			t.Fatalf("%q: %v", value, err)
		}
		secrets := c.Secrets()
		if slices.Contains(secrets, "") || !slices.Contains(secrets, m["APIFY_TOKEN"]) || (want != "" && !slices.Contains(secrets, want)) {
			t.Errorf("%q: %d secrets, one is missing or empty", value, len(secrets))
		}
	}
	// Nothing could be sent with these, so every start would fail.
	for _, bad := range []string{"two words-SECRET", "two\nlines-SECRET", "nul\x00-SECRET", "\u201cquoted-SECRET\u201d"} {
		m := valid()
		m["APIFY_RUN_TOKEN"] = bad
		if _, err := load(m); err == nil || !strings.Contains(err.Error(), "APIFY_RUN_TOKEN") || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%q: %v", bad, err)
		}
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
