package store_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/internal/testdb"
)

// Port 1 on localhost refuses connections immediately: a stand-in for
// "database not up yet". The password is a canary that must never leak.
const unreachableURL = "postgres://ledgerd:canary-s3cret@127.0.0.1:1/ledgerd?sslmode=disable&connect_timeout=1"

func TestOpenPoolRetriesThenFails(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))

	start := time.Now()
	_, err := store.OpenPool(context.Background(), unreachableURL, store.PoolOptions{
		ConnectAttempts: 3,
		RetryBaseDelay:  10 * time.Millisecond,
		Logger:          logger,
	})
	if err == nil {
		t.Fatal("expected error for unreachable database")
	}
	if !strings.Contains(err.Error(), "gave up after 3 attempts") {
		t.Errorf("error should say how many attempts were made: %v", err)
	}
	// 3 attempts means 2 waits between them, each logged once.
	if n := strings.Count(logs.String(), "database not reachable, retrying"); n != 2 {
		t.Errorf("retry warnings logged = %d, want 2\n%s", n, logs.String())
	}
	// Backoff: waits of >=10ms and >=20ms.
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Errorf("returned after %v; backoff not applied", elapsed)
	}
	for name, s := range map[string]string{"error": err.Error(), "logs": logs.String()} {
		if strings.Contains(s, "canary-s3cret") {
			t.Errorf("database password leaked into %s: %s", name, s)
		}
	}
}

func TestOpenPoolStopsRetryingOnCancel(t *testing.T) {
	t.Parallel()
	// SIGTERM while waiting for the database must not hang startup.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := store.OpenPool(ctx, unreachableURL, store.PoolOptions{
		ConnectAttempts: 100,
		RetryBaseDelay:  time.Second,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v to notice cancellation", elapsed)
	}
}

func TestStatementTimeoutCancelsSlowQuery(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	pool, err := store.OpenPool(context.Background(), db.URL, store.PoolOptions{StatementTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	start := time.Now()
	_, err = pool.Exec(context.Background(), "SELECT pg_sleep(5)")
	var pgErr *pgconn.PgError
	// 57014 = query_canceled: Postgres itself killed the statement.
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("err = %v, want SQLSTATE 57014 query_canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("slow query ran for %v despite 100ms statement_timeout", elapsed)
	}
}
