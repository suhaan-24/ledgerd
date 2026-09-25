package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

// env turns a map into a getenv function, so tests never touch the real
// process environment (and can run in parallel).
func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

const testSecret = "0123456789abcdef0123456789abcdef-test"

// base returns the minimum valid environment plus overrides.
func base(extra map[string]string) func(string) string {
	m := map[string]string{"DATABASE_URL": "postgres://x", "JWT_SECRET": testSecret}
	for k, v := range extra {
		m[k] = v
	}
	return env(m)
}

func TestLoadDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Load(base(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.ShutdownTimeout != 15*time.Second {
		t.Errorf("ShutdownTimeout = %v, want 15s", cfg.ShutdownTimeout)
	}
	if cfg.DBMaxConns != 10 {
		t.Errorf("DBMaxConns = %d, want 10", cfg.DBMaxConns)
	}
	if !cfg.MigrateOnStart {
		t.Error("MigrateOnStart = false, want true")
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want INFO", cfg.LogLevel)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Parallel()
	cfg, err := Load(base(map[string]string{
		"PORT":             "10000",
		"DB_MAX_CONNS":     "25",
		"SHUTDOWN_TIMEOUT": "30s",
		"MIGRATE_ON_START": "false",
		"LOG_LEVEL":        "debug",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTPAddr != ":10000" {
		t.Errorf("HTTPAddr = %q, want :10000 (from PORT)", cfg.HTTPAddr)
	}
	if cfg.DBMaxConns != 25 || cfg.ShutdownTimeout != 30*time.Second || cfg.MigrateOnStart || cfg.LogLevel != slog.LevelDebug {
		t.Errorf("overrides not applied: %+v", cfg)
	}
}

func TestHTTPAddrBeatsPort(t *testing.T) {
	t.Parallel()
	cfg, err := Load(base(map[string]string{"PORT": "1", "HTTP_ADDR": "127.0.0.1:9000"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != "127.0.0.1:9000" {
		t.Errorf("HTTPAddr = %q", cfg.HTTPAddr)
	}
}

func TestLoadReportsAllErrors(t *testing.T) {
	t.Parallel()
	_, err := Load(env(map[string]string{
		"DB_MAX_CONNS":     "zero",
		"SHUTDOWN_TIMEOUT": "-1s",
		"LOG_LEVEL":        "loud",
	}))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"DATABASE_URL", "JWT_SECRET", "DB_MAX_CONNS", "SHUTDOWN_TIMEOUT", "LOG_LEVEL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestRefusesShortJWTSecretWithoutEchoingIt(t *testing.T) {
	t.Parallel()
	_, err := Load(env(map[string]string{"DATABASE_URL": "x", "JWT_SECRET": "short-secret-value"}))
	if err == nil || !strings.Contains(err.Error(), "JWT_SECRET must be at least 32 bytes") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "short-secret-value") {
		t.Error("error message leaks the secret value")
	}
}

func TestInvalidLimitsRejected(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"MAX_TRANSFER_PAISE":  "0",
		"MAX_BALANCE_PAISE":   "-5",
		"RATE_LIMIT_RPS":      "NaN",
		"BCRYPT_COST":         "40",
		"WEBHOOK_URL":         "ftp://example.com",
		"AUTH_RATE_LIMIT_RPS": "0",
		"DEPOSITS_ENABLED":    "maybe",
	}
	for k, v := range cases {
		if _, err := Load(base(map[string]string{k: v})); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s=%s: err = %v, want error naming %s", k, v, err, k)
		}
	}
	if _, err := Load(base(map[string]string{"MAX_TRANSFER_PAISE": "100", "MAX_BALANCE_PAISE": "50"})); err == nil {
		t.Error("MAX_TRANSFER_PAISE > MAX_BALANCE_PAISE should be rejected")
	}
}

func TestDemoLimitsConfig(t *testing.T) {
	t.Parallel()
	cfg, err := Load(base(nil))
	if err != nil || cfg.MaxAccountsPerUser != 5 || cfg.DailyDepositLimitPaise != 100_000_000 || !cfg.DepositsEnabled {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	cfg, err = Load(base(map[string]string{"DEPOSITS_ENABLED": "false", "MAX_ACCOUNTS_PER_USER": "0", "DAILY_DEPOSIT_LIMIT_PAISE": "0"}))
	if err != nil || cfg.DepositsEnabled || cfg.MaxAccountsPerUser != 0 || cfg.DailyDepositLimitPaise != 0 {
		t.Fatalf("overrides: %+v %v", cfg, err)
	}
}
