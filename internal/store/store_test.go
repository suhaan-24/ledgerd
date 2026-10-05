package store_test

import (
	"context"
	"testing"

	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/internal/testdb"
)

// TestMigrationsRoundTrip proves every down-migration cleanly reverses its
// up-migration: up (done by testdb.New) -> down -> up must succeed and leave
// the schema in place.
func TestMigrationsRoundTrip(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	if !tableExists(t, db, "users") {
		t.Fatal("users table missing after up")
	}
	if err := store.MigrateDown(db.URL); err != nil {
		t.Fatalf("down: %v", err)
	}
	if tableExists(t, db, "users") {
		t.Fatal("users table still present after down")
	}
	if err := store.Migrate(db.URL); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if !tableExists(t, db, "users") {
		t.Fatal("users table missing after second up")
	}
	// Running Up when nothing is pending must be a no-op, not an error:
	// every replica runs it on every start.
	if err := store.Migrate(db.URL); err != nil {
		t.Fatalf("idempotent up: %v", err)
	}
	if err := store.New(db.Pool).Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func tableExists(t *testing.T, db *testdb.DB, name string) bool {
	t.Helper()
	var ok bool
	err := db.Pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'public' AND table_name = $1)`,
		name).Scan(&ok)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}
