// Package store owns every SQL statement ledgerd runs. Nothing outside this
// package builds SQL strings; the rest of the code talks to Go methods.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5" // registers the pgx5:// driver
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/suhaan-24/ledgerd/migrations"
)

// Store wraps the connection pool. Later phases hang query methods off it.
type Store struct {
	pool *pgxpool.Pool
}

// New wraps an existing pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Pool exposes the underlying pool (used by health checks and tests).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Ping checks that the database is reachable. /readyz calls this.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// PoolOptions tune OpenPool.
type PoolOptions struct {
	MaxConns int32
	// StatementTimeout is sent to Postgres as the session's statement_timeout,
	// so the server itself kills runaway queries even if a client forgets a
	// context deadline. Zero leaves the server default (no limit).
	StatementTimeout time.Duration
	// ConnectAttempts is how many times to try reaching the database before
	// giving up. Values below 1 mean 1.
	ConnectAttempts int
	// RetryBaseDelay is the first backoff delay; it doubles each attempt
	// (capped at 10s) with jitter added. Zero means 500ms.
	RetryBaseDelay time.Duration
	// Logger receives one warning per failed attempt. Nil disables logging.
	Logger *slog.Logger
}

// OpenPool creates a pgx connection pool and verifies it with a ping.
//
// At startup the database is often not ready yet (docker compose starting
// both containers at once, a Neon database waking from sleep). Instead of
// crashing on the first refused connection, we retry with exponential backoff
// and jitter, then return an error so main exits non-zero with a clear log.
func OpenPool(ctx context.Context, databaseURL string, opts PoolOptions) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		// pgx's parse errors already redact the password; never wrap the
		// raw URL into an error ourselves.
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	if opts.MaxConns > 0 {
		cfg.MaxConns = opts.MaxConns
	}
	if opts.StatementTimeout > 0 {
		cfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(opts.StatementTimeout.Milliseconds(), 10)
	}
	attempts := max(opts.ConnectAttempts, 1)
	delay := opts.RetryBaseDelay
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err == nil {
			pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = pool.Ping(pingCtx)
			cancel()
			if err == nil {
				return pool, nil
			}
			pool.Close()
		}
		lastErr = err
		if attempt == attempts {
			break
		}

		// Full delay plus up to 50% jitter, so many replicas restarting
		// together don't hammer the database in lockstep.
		wait := delay + rand.N(delay/2+1) //nolint:gosec // jitter, not security: math/rand is correct here
		if opts.Logger != nil {
			opts.Logger.WarnContext(ctx, "database not reachable, retrying",
				"attempt", attempt, "max_attempts", attempts, "retry_in", wait.String(), "err", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect to database: %w (last error: %w)", ctx.Err(), lastErr)
		case <-time.After(wait):
		}
		delay = min(delay*2, 10*time.Second)
	}
	return nil, fmt.Errorf("connect to database: gave up after %d attempts: %w", attempts, lastErr)
}

// Migrate applies every pending up-migration embedded in the binary.
//
// golang-migrate takes a Postgres advisory lock while it runs, so two replicas
// starting at the same time cannot apply the same migration twice: one waits
// for the other, then sees there is nothing left to do.
func Migrate(databaseURL string) error {
	m, err := newMigrator(databaseURL)
	if err != nil {
		return err
	}
	defer closeMigrator(m)

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

// MigrateDown rolls back every migration. Only tests use it, to prove each
// down-migration really undoes its up-migration.
func MigrateDown(databaseURL string) error {
	m, err := newMigrator(databaseURL)
	if err != nil {
		return err
	}
	defer closeMigrator(m)

	if err := m.Down(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("revert migrations: %w", err)
	}
	return nil
}

func newMigrator(databaseURL string) (*migrate.Migrate, error) {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations: %w", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, migrateURL(databaseURL))
	if err != nil {
		return nil, fmt.Errorf("init migrator: %w", err)
	}
	return m, nil
}

func closeMigrator(m *migrate.Migrate) {
	// Close returns separate errors for source and database; both are
	// harmless at this point because the work is already done or failed.
	_, _ = m.Close()
}

// migrateURL rewrites a standard postgres:// URL to the pgx5:// scheme that
// golang-migrate's pgx/v5 driver registers itself under.
func migrateURL(databaseURL string) string {
	for _, prefix := range []string{"postgresql://", "postgres://"} {
		if strings.HasPrefix(databaseURL, prefix) {
			return "pgx5://" + strings.TrimPrefix(databaseURL, prefix)
		}
	}
	return databaseURL
}
