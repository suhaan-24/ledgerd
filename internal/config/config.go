// Package config loads ledgerd's configuration from environment variables.
//
// Environment variables are the only configuration source (12-factor style):
// the same image runs unchanged on a laptop, in docker compose, in Kubernetes
// and on Render, and secrets never live in files baked into the image.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config holds every tunable value. Fields are grouped by concern.
type Config struct {
	// HTTP
	HTTPAddr           string        // address the server listens on, e.g. ":8080"
	ShutdownTimeout    time.Duration // how long to wait for in-flight requests on SIGTERM
	ShutdownDelay      time.Duration // fail /readyz this long before draining (lets load balancers notice)
	RequestTimeout     time.Duration // per-request deadline
	MaxBodyBytes       int64         // larger request bodies get 413
	RateLimitRPS       float64       // per-user sustained rate
	RateLimitBurst     int           // token-bucket size
	AuthRateLimitRPS   float64       // per-IP rate for signup/login
	AuthRateLimitBurst int
	TrustProxy         bool // take client IP from X-Forwarded-For (only behind a trusted proxy)

	// Auth
	JWTSecret  []byte
	JWTTTL     time.Duration
	BcryptCost int

	// Ledger
	MaxTransferPaise int64
	MaxBalancePaise  int64
	IdempotencyTTL   time.Duration
	// Abuse limits for the public demo (0 = unlimited)
	MaxAccountsPerUser     int
	DailyDepositLimitPaise int64
	DepositsEnabled        bool

	// Outbox
	OutboxWorkers      int
	OutboxPollInterval time.Duration
	OutboxMaxAttempts  int
	WebhookURL         string

	// Database
	DatabaseURL        string        // postgres://user:pass@host:5432/db?sslmode=disable
	DBMaxConns         int32         // upper bound on pooled connections
	DBStatementTimeout time.Duration // Postgres cancels any statement running longer
	DBConnectAttempts  int           // startup connection attempts before giving up
	MigrateOnStart     bool          // run pending migrations before serving traffic

	// Logging
	LogLevel slog.Level
}

// Load reads configuration using getenv (os.Getenv in production, a map in
// tests). It collects every problem instead of stopping at the first one, so
// a misconfigured deploy reports all missing variables in a single log line.
//
// Error messages name the variable but never echo a secret's value.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		HTTPAddr:               ":8080",
		ShutdownTimeout:        15 * time.Second,
		RequestTimeout:         10 * time.Second,
		MaxBodyBytes:           64 << 10,
		RateLimitRPS:           10,
		RateLimitBurst:         20,
		AuthRateLimitRPS:       1,
		AuthRateLimitBurst:     10,
		MaxAccountsPerUser:     5,
		DailyDepositLimitPaise: 100_000_000, // ₹10,00,000 per user per 24h
		DepositsEnabled:        true,
		JWTTTL:                 time.Hour,
		BcryptCost:             12,
		MaxTransferPaise:       10_000_000,    // ₹1,00,000 per transaction
		MaxBalancePaise:        1_000_000_000, // ₹1,00,00,000 per account
		IdempotencyTTL:         24 * time.Hour,
		OutboxWorkers:          4,
		OutboxPollInterval:     500 * time.Millisecond,
		OutboxMaxAttempts:      8,
		DBMaxConns:             10,
		DBStatementTimeout:     5 * time.Second,
		DBConnectAttempts:      6,
		MigrateOnStart:         true,
		LogLevel:               slog.LevelInfo,
	}
	p := parser{getenv: getenv}

	// Render (and Heroku-style platforms) tell the app which port to bind via
	// PORT. HTTP_ADDR wins if both are set because it is more specific.
	if v := getenv("PORT"); v != "" {
		cfg.HTTPAddr = ":" + v
	}
	if v := getenv("HTTP_ADDR"); v != "" {
		cfg.HTTPAddr = v
	}

	cfg.DatabaseURL = getenv("DATABASE_URL")
	if cfg.DatabaseURL == "" {
		p.fail("DATABASE_URL is required")
	}
	secret := getenv("JWT_SECRET")
	switch {
	case secret == "":
		p.fail("JWT_SECRET is required (generate one with: openssl rand -base64 48)")
	case len(secret) < 32:
		p.fail("JWT_SECRET must be at least 32 bytes")
	}
	cfg.JWTSecret = []byte(secret)

	cfg.WebhookURL = getenv("WEBHOOK_URL")
	if cfg.WebhookURL != "" {
		if u, err := url.Parse(cfg.WebhookURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			p.fail("WEBHOOK_URL must be an http(s) URL")
		}
	}

	p.duration("SHUTDOWN_TIMEOUT", &cfg.ShutdownTimeout, false)
	p.duration("SHUTDOWN_DELAY", &cfg.ShutdownDelay, true)
	p.duration("REQUEST_TIMEOUT", &cfg.RequestTimeout, false)
	p.duration("JWT_TTL", &cfg.JWTTTL, false)
	p.duration("IDEMPOTENCY_TTL", &cfg.IdempotencyTTL, false)
	p.duration("OUTBOX_POLL_INTERVAL", &cfg.OutboxPollInterval, false)
	p.duration("DB_STATEMENT_TIMEOUT", &cfg.DBStatementTimeout, false)

	p.int64("MAX_BODY_BYTES", &cfg.MaxBodyBytes, 1, 10<<20)
	p.int64("MAX_TRANSFER_PAISE", &cfg.MaxTransferPaise, 1, math.MaxInt64)
	p.int64("MAX_BALANCE_PAISE", &cfg.MaxBalancePaise, 1, math.MaxInt64)
	p.int("RATE_LIMIT_BURST", &cfg.RateLimitBurst, 1, 1_000_000)
	p.int("AUTH_RATE_LIMIT_BURST", &cfg.AuthRateLimitBurst, 1, 1_000_000)
	p.int("MAX_ACCOUNTS_PER_USER", &cfg.MaxAccountsPerUser, 0, 1_000_000)
	p.int64("DAILY_DEPOSIT_LIMIT_PAISE", &cfg.DailyDepositLimitPaise, 0, math.MaxInt64)
	p.int("BCRYPT_COST", &cfg.BcryptCost, 4, 16)
	p.int("OUTBOX_WORKERS", &cfg.OutboxWorkers, 1, 256)
	p.int("OUTBOX_MAX_ATTEMPTS", &cfg.OutboxMaxAttempts, 1, 1000)
	p.int("DB_CONNECT_ATTEMPTS", &cfg.DBConnectAttempts, 1, 1000)
	maxConns := int64(cfg.DBMaxConns)
	p.int64("DB_MAX_CONNS", &maxConns, 1, 1000)
	cfg.DBMaxConns = int32(maxConns) //nolint:gosec // bounded to 1000 above

	p.rate("RATE_LIMIT_RPS", &cfg.RateLimitRPS)
	p.rate("AUTH_RATE_LIMIT_RPS", &cfg.AuthRateLimitRPS)
	p.bool("MIGRATE_ON_START", &cfg.MigrateOnStart)
	p.bool("DEPOSITS_ENABLED", &cfg.DepositsEnabled)
	p.bool("TRUST_PROXY", &cfg.TrustProxy)

	if v := getenv("LOG_LEVEL"); v != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(strings.ToUpper(v))); err != nil {
			p.fail(fmt.Sprintf("LOG_LEVEL must be debug, info, warn or error, got %q", v))
		}
	}
	if cfg.MaxTransferPaise > cfg.MaxBalancePaise {
		p.fail("MAX_TRANSFER_PAISE must not exceed MAX_BALANCE_PAISE")
	}
	return cfg, errors.Join(p.errs...)
}

type parser struct {
	getenv func(string) string
	errs   []error
}

func (p *parser) fail(msg string) { p.errs = append(p.errs, errors.New(msg)) }

func (p *parser) duration(name string, dst *time.Duration, allowZero bool) {
	v := p.getenv(name)
	if v == "" {
		return
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 || (d == 0 && !allowZero) {
		p.fail(fmt.Sprintf("%s must be a positive duration like 15s, got %q", name, v))
		return
	}
	*dst = d
}

func (p *parser) int64(name string, dst *int64, lo, hi int64) {
	v := p.getenv(name)
	if v == "" {
		return
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < lo || n > hi {
		p.fail(fmt.Sprintf("%s must be an integer between %d and %d, got %q", name, lo, hi, v))
		return
	}
	*dst = n
}

func (p *parser) int(name string, dst *int, lo, hi int) {
	n := int64(*dst)
	p.int64(name, &n, int64(lo), int64(hi))
	*dst = int(n)
}

func (p *parser) rate(name string, dst *float64) {
	v := p.getenv(name)
	if v == "" {
		return
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		p.fail(fmt.Sprintf("%s must be a positive number, got %q", name, v))
		return
	}
	*dst = f
}

func (p *parser) bool(name string, dst *bool) {
	v := p.getenv(name)
	if v == "" {
		return
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail(fmt.Sprintf("%s must be true or false, got %q", name, v))
		return
	}
	*dst = b
}
