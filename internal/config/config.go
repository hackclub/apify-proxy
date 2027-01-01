// Package config loads and validates settings from the environment.
package config

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hackclub/apify-proxy/internal/money"
)

// Config holds every setting of the service.
type Config struct {
	Port        int
	DatabaseURL string
	PublicURL   string
	LogLevel    slog.Level
	// MigrateOnStart lets the server update the schema itself.
	MigrateOnStart bool

	ApifyToken   string
	ApifyBaseURL string
	// ApifyMCPURL is Apify's own MCP server.
	ApifyMCPURL string
	// MCPAllowedOrigins are the web origins, besides PublicURL, whose pages may
	// call the MCP server.
	MCPAllowedOrigins []string
	// TokenRequestsEnabled lets agents ask for limited tokens, which managers
	// of HCB organizations approve.
	TokenRequestsEnabled bool

	HCBBaseURL      string
	HCBClientID     string
	HCBClientSecret string
	HCBParentOrgID  string

	EncryptionKey     []byte
	encryptionKeyText string // original encoding for log redaction
	AdminUsername     string
	AdminPassword     string

	CacheDefaultTTL time.Duration
	MaxBodyBytes    int64
	SyncTimeout     time.Duration
	WorkerInterval  time.Duration

	DefaultRunMaxMicros     int64
	DefaultSpendLimitMicros int64
	// RunReserveMicros is what a run reserves at least for each GB of its
	// memory and each hour between two checks.
	RunReserveMicros int64
	// MaxOpenRunsPerKey and MaxOpenRunsPerAccount can be zero for no limit.
	MaxOpenRunsPerKey, MaxOpenRunsPerAccount int64
	AllowFullPermissionActors                bool
	SettleDelays                             []time.Duration
	RunReconcileInterval                     time.Duration

	BillingEnabled  bool
	BillingMinCents int64
	BillingInterval time.Duration
	ReconcileWindow time.Duration
}

// Load reads settings through getenv. It reports every problem at once and
// never includes a value in an error, since values can be secrets.
func Load(getenv func(string) string) (*Config, error) {
	l := &loader{getenv: getenv}
	c := &Config{
		Port:        int(l.integer("PORT", 8080, 1, 65535)),
		DatabaseURL: l.required("DATABASE_URL"),
		PublicURL:   l.url("PUBLIC_URL", ""),

		MigrateOnStart: l.boolean("MIGRATE_ON_START", false),

		ApifyToken:   l.required("APIFY_TOKEN"),
		ApifyBaseURL: l.url("APIFY_BASE_URL", "https://api.apify.com"),
		ApifyMCPURL:  l.url("APIFY_MCP_URL", "https://mcp.apify.com"),

		MCPAllowedOrigins:    l.origins("MCP_ALLOWED_ORIGINS"),
		TokenRequestsEnabled: l.boolean("TOKEN_REQUESTS_ENABLED", true),

		HCBBaseURL:      l.url("HCB_BASE_URL", "https://hcb.hackclub.com"),
		HCBClientID:     l.get("HCB_CLIENT_ID"),
		HCBClientSecret: l.get("HCB_CLIENT_SECRET"),
		HCBParentOrgID:  l.get("HCB_PARENT_ORG_ID"),

		encryptionKeyText: l.required("TOKEN_ENCRYPTION_KEY"),
		AdminUsername:     l.required("ADMIN_USERNAME"),
		AdminPassword:     l.required("ADMIN_PASSWORD"),

		CacheDefaultTTL: l.duration("CACHE_DEFAULT_TTL", 24*time.Hour, 0),
		MaxBodyBytes:    l.integer("MAX_BODY_BYTES", 32<<20, 1024, 1<<30),
		SyncTimeout:     l.duration("SYNC_TIMEOUT", 300*time.Second, time.Second),
		WorkerInterval:  l.duration("WORKER_INTERVAL", 5*time.Second, 10*time.Millisecond),

		DefaultRunMaxMicros:       l.usd("DEFAULT_RUN_MAX_USD", 5*money.MicrosPerUSD),
		DefaultSpendLimitMicros:   l.usd("DEFAULT_SPEND_LIMIT_USD", 50*money.MicrosPerUSD),
		RunReserveMicros:          l.usd("RUN_RESERVE_USD_PER_GB_HOUR", money.MicrosPerUSD/5),
		MaxOpenRunsPerKey:         l.integer("MAX_OPEN_RUNS_PER_KEY", 25, 0, 1_000_000),
		MaxOpenRunsPerAccount:     l.integer("MAX_OPEN_RUNS_PER_ACCOUNT", 100, 0, 1_000_000),
		AllowFullPermissionActors: l.boolean("ALLOW_FULL_PERMISSION_ACTORS", false),
		SettleDelays:              l.delays("SETTLE_DELAYS", "10s,1h,24h"),
		RunReconcileInterval:      l.duration("RUN_RECONCILE_INTERVAL", 15*time.Minute, 10*time.Millisecond),

		BillingEnabled:  l.boolean("BILLING_ENABLED", true),
		BillingMinCents: l.integer("BILLING_MIN_CENTS", 100, 1, 100_000_000),
		BillingInterval: l.duration("BILLING_INTERVAL", 24*time.Hour, 10*time.Millisecond),
		ReconcileWindow: l.duration("BILLING_RECONCILE_WINDOW", 2*time.Hour, 10*time.Millisecond),
	}
	c.EncryptionKey = l.key(c.encryptionKeyText)
	if c.AdminPassword != "" && len(c.AdminPassword) < 12 {
		l.fail("ADMIN_PASSWORD", "must have at least 12 characters")
	}
	if c.AdminUsername != "" && strings.Contains(c.AdminUsername, ":") {
		l.fail("ADMIN_USERNAME", "must not contain a colon")
	}
	if level := l.get("LOG_LEVEL"); level != "" {
		if err := c.LogLevel.UnmarshalText([]byte(level)); err != nil {
			l.fail("LOG_LEVEL", "must be debug, info, warn or error")
		}
	}
	if c.BillingEnabled {
		for _, k := range []string{"HCB_CLIENT_ID", "HCB_CLIENT_SECRET", "HCB_PARENT_ORG_ID"} {
			if l.get(k) == "" {
				l.fail(k, "is required because billing is on; set BILLING_ENABLED=false to run without billing")
			}
		}
	}
	if len(l.errs) > 0 {
		return nil, errors.Join(l.errs...)
	}
	return c, nil
}

// Secrets lists the values that must never appear in logs.
func (c *Config) Secrets() []string {
	return []string{c.ApifyToken, c.HCBClientSecret, c.AdminPassword, c.DatabaseURL, c.encryptionKeyText}
}

type loader struct {
	getenv func(string) string
	errs   []error
}

func (l *loader) fail(key, problem string) {
	l.errs = append(l.errs, fmt.Errorf("%s %s", key, problem))
}

func (l *loader) get(key string) string { return strings.TrimSpace(l.getenv(key)) }

func (l *loader) required(key string) string {
	v := l.get(key)
	if v == "" {
		l.fail(key, "is required")
	}
	return v
}

func (l *loader) url(key, fallback string) string {
	v := l.get(key)
	if v == "" {
		v = fallback
	}
	if v == "" {
		l.fail(key, "is required")
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		l.fail(key, "must be a plain URL such as https://example.com")
		return ""
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	local := host == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		l.fail(key, "must use https")
	}
	return strings.TrimRight(v, "/")
}

func (l *loader) integer(key string, fallback, low, high int64) int64 {
	v := l.get(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < low || n > high {
		l.fail(key, fmt.Sprintf("must be a whole number from %d to %d", low, high))
	}
	return n
}

func (l *loader) boolean(key string, fallback bool) bool {
	v := l.get(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.fail(key, "must be true or false")
	}
	return b
}

// origins reads web origins such as https://app.example.com.
func (l *loader) origins(key string) []string {
	var out []string
	for v := range strings.SplitSeq(l.get(key), ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Scheme+"://"+u.Host != v {
			l.fail(key, "must be origins such as https://app.example.com, separated by commas")
			return nil
		}
		out = append(out, v)
	}
	return out
}

func (l *loader) duration(key string, fallback, low time.Duration) time.Duration {
	v := l.get(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < low {
		l.fail(key, fmt.Sprintf("must be a duration of at least %s, such as 24h", low))
	}
	return d
}

func (l *loader) delays(key, fallback string) []time.Duration {
	v := l.get(key)
	if v == "" {
		v = fallback
	}
	var out []time.Duration
	for part := range strings.SplitSeq(v, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(part))
		if err != nil || d < 0 || (len(out) > 0 && d <= out[len(out)-1]) {
			l.fail(key, "must be increasing durations such as 10s,1h,24h")
			return nil
		}
		out = append(out, d)
	}
	return out
}

func (l *loader) usd(key string, fallback int64) int64 {
	v := l.get(key)
	if v == "" {
		return fallback
	}
	n, err := money.ParseUSD(v)
	if err != nil || n == 0 {
		l.fail(key, "must be a positive USD amount such as 5")
	}
	return n
}

// key accepts 32 bytes as base64 or hex.
func (l *loader) key(v string) []byte {
	if v == "" {
		return nil
	}
	if b, err := hex.DecodeString(v); err == nil && len(b) == 32 {
		return b
	}
	if b, err := base64.StdEncoding.DecodeString(v); err == nil && len(b) == 32 {
		return b
	}
	l.fail("TOKEN_ENCRYPTION_KEY", "must be 32 random bytes in base64 or hex (openssl rand -base64 32)")
	return nil
}
