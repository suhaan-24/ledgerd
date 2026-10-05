// Package testdb gives integration tests a real, freshly migrated Postgres
// database. It is imported only from _test.go files.
//
// Where the server comes from:
//   - TEST_DATABASE_URL set (CI service container, or `make db-up` locally):
//     use that server.
//   - otherwise: start a throwaway postgres:16 container with testcontainers-go,
//     once per test binary.
//
// Every call to New creates its own database on that server, so tests (and
// test packages, which `go test` runs in parallel) never see each other's rows.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/suhaan-24/ledgerd/internal/store"
)

var (
	serverOnce sync.Once
	serverURL  string
	serverErr  error
)

func server() (string, error) {
	serverOnce.Do(func() {
		if u := os.Getenv("TEST_DATABASE_URL"); u != "" {
			serverURL = u
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// The container is removed by testcontainers' reaper when the test
		// process exits, so there is no explicit Terminate here.
		c, err := postgres.Run(ctx, "postgres:16-alpine",
			postgres.WithDatabase("ledgerd"),
			postgres.WithUsername("ledgerd"),
			postgres.WithPassword("ledgerd"),
			postgres.BasicWaitStrategies(),
		)
		if err != nil {
			serverErr = fmt.Errorf("start postgres container (is Docker running? or set TEST_DATABASE_URL): %w", err)
			return
		}
		serverURL, serverErr = c.ConnectionString(ctx, "sslmode=disable")
	})
	return serverURL, serverErr
}

// DB is one isolated, migrated test database.
type DB struct {
	URL  string
	Pool *pgxpool.Pool
}

// New creates a fresh database, applies all migrations, and registers cleanup
// that drops it when the test ends. Skipped under `go test -short`.
func New(t testing.TB) *DB {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test: skipped with -short")
	}

	base, err := server()
	if err != nil {
		t.Fatal(err)
	}

	name := "test_" + randomHex(t, 8)
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to test server: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}

	dbURL, err := withDatabase(base, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(dbURL); err != nil {
		t.Fatalf("migrate %s: %v", name, err)
	}
	pool, err := store.OpenPool(ctx, dbURL, store.PoolOptions{MaxConns: 20, StatementTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}

	t.Cleanup(func() {
		pool.Close()
		c, err := pgx.Connect(context.Background(), base)
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		defer func() { _ = c.Close(context.Background()) }()
		if _, err := c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("drop database %s: %v", name, err)
		}
	})
	return &DB{URL: dbURL, Pool: pool}
}

// withDatabase returns base with its database name replaced.
func withDatabase(base, name string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse test database URL: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

func randomHex(t testing.TB, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
