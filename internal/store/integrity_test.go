package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suhaan-24/ledgerd/internal/auth"
	"github.com/suhaan-24/ledgerd/internal/ledger"
	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/internal/testdb"
)

// fixture creates a user with two accounts and one real 100-paise transfer
// (deposit) so the tables have rows to attack.
type fixture struct {
	db         *testdb.DB
	st         *store.Store
	user       uuid.UUID
	a, b       uuid.UUID
	transferID uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testdb.New(t)
	st := store.New(db.Pool)
	ctx := context.Background()
	u, err := st.CreateUser(ctx, "fixture@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := st.CreateAccount(ctx, u.ID, 0)
	b, _ := st.CreateAccount(ctx, u.ID, 0)
	svc := ledger.NewService(st, ledger.Config{MaxTransferPaise: 1e6, MaxBalancePaise: 1e9, IdempotencyTTL: 3600e9}, func(ledger.Transfer, error) (int, []byte) { return 201, []byte("{}") })
	if _, err := svc.Deposit(ctx, ledger.DepositInput{UserID: u.ID, AccountID: a.ID, Amount: 100, IdempotencyKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	var tid uuid.UUID
	if err := db.Pool.QueryRow(ctx, `SELECT id FROM transfers LIMIT 1`).Scan(&tid); err != nil {
		t.Fatal(err)
	}
	return &fixture{db: db, st: st, user: u.ID, a: a.ID, b: b.ID, transferID: tid}
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestDatabaseConstraints(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	cases := []struct {
		name, sql string
		args      []any
		state     string
	}{
		{"user balance cannot go negative", `UPDATE accounts SET balance = -1 WHERE id = $1`, []any{f.a}, "23514"},
		{"transfer amount must be positive", `INSERT INTO transfers (id, kind, from_account_id, to_account_id, amount) VALUES ($1, 'transfer', $2, $3, 0)`, []any{uuid.New(), f.a, f.b}, "23514"},
		{"transfer to self rejected", `INSERT INTO transfers (id, kind, from_account_id, to_account_id, amount) VALUES ($1, 'transfer', $2, $2, 5)`, []any{uuid.New(), f.a}, "23514"},
		{"entry amount cannot be zero", `INSERT INTO ledger_entries (id, transfer_id, account_id, amount, balance_after) VALUES ($1, $2, $3, 0, 0)`, []any{uuid.New(), f.transferID, f.b}, "23514"},
		{"entry must reference a real account", `INSERT INTO ledger_entries (id, transfer_id, account_id, amount, balance_after) VALUES ($1, $2, $3, 1, 1)`, []any{uuid.New(), f.transferID, uuid.New()}, "23503"},
		{"account must reference a real user", `INSERT INTO accounts (user_id) VALUES ($1)`, []any{uuid.New()}, "23503"},
		{"user account needs an owner", `INSERT INTO accounts (kind) VALUES ('user')`, nil, "23514"},
		{"only INR", `INSERT INTO accounts (user_id, currency) VALUES ($1, 'USD')`, []any{f.user}, "23514"},
		{"unknown status", `UPDATE accounts SET status = 'deleted' WHERE id = $1`, []any{f.a}, "23514"},
		{"idempotency key unique per user", `INSERT INTO idempotency_keys (user_id, key, request_hash, expires_at) VALUES ($1, 'k1', decode(repeat('00', 32), 'hex'), now())`, []any{f.user}, "23505"},
		{"email stored lower-case only", `INSERT INTO users (email, password_hash) VALUES ('Mixed@Example.com', 'h')`, nil, "23514"},
		{"email NOT NULL", `INSERT INTO users (email, password_hash) VALUES (NULL, 'h')`, nil, "23502"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := f.db.Pool.Exec(ctx, c.sql, c.args...)
			if got := sqlState(err); got != c.state {
				t.Fatalf("SQLSTATE %q (err %v), want %s", got, err, c.state)
			}
		})
	}
	// The system account is the one account allowed below zero.
	if _, err := f.db.Pool.Exec(ctx, `UPDATE accounts SET balance = balance - 1 WHERE id = $1`, ledger.SystemAccountID); err != nil {
		t.Errorf("system account must be allowed negative: %v", err)
	}
}

func TestLedgerIsAppendOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	for _, sql := range []string{
		`UPDATE ledger_entries SET amount = amount * 2`,
		`DELETE FROM ledger_entries`,
		`TRUNCATE ledger_entries CASCADE`,
		`UPDATE transfers SET amount = 1`,
		`DELETE FROM transfers`,
		`TRUNCATE transfers CASCADE`,
	} {
		if _, err := f.db.Pool.Exec(ctx, sql); sqlState(err) != "23001" {
			t.Errorf("%s: err = %v, want restrict_violation (23001) from the append-only trigger", sql, err)
		}
	}
	var n int
	f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM ledger_entries`).Scan(&n) //nolint:errcheck
	if n != 2 {
		t.Fatalf("entries = %d, want 2", n)
	}
}

// TestUnbalancedTransferCannotCommit: the deferred trigger rejects, at
// COMMIT, a transfer whose entries do not net to zero, even if application
// code tried to write one.
func TestUnbalancedTransferCannotCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	attempts := map[string]func(tx pgx.Tx, tid uuid.UUID) error{
		"single entry": func(tx pgx.Tx, tid uuid.UUID) error {
			_, err := tx.Exec(ctx, `INSERT INTO ledger_entries (id, transfer_id, account_id, amount, balance_after) VALUES ($1, $2, $3, -50, 0)`, uuid.New(), tid, f.a)
			return err
		},
		"entries that do not sum to zero": func(tx pgx.Tx, tid uuid.UUID) error {
			if _, err := tx.Exec(ctx, `INSERT INTO ledger_entries (id, transfer_id, account_id, amount, balance_after) VALUES ($1, $2, $3, -50, 50)`, uuid.New(), tid, f.a); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO ledger_entries (id, transfer_id, account_id, amount, balance_after) VALUES ($1, $2, $3, 49, 49)`, uuid.New(), tid, f.b)
			return err
		},
		"no entries at all": func(pgx.Tx, uuid.UUID) error { return nil },
	}
	for name, write := range attempts {
		t.Run(name, func(t *testing.T) {
			err := pgx.BeginFunc(ctx, f.db.Pool, func(tx pgx.Tx) error {
				tid := uuid.New()
				if _, err := tx.Exec(ctx, `INSERT INTO transfers (id, kind, from_account_id, to_account_id, amount) VALUES ($1, 'transfer', $2, $3, 50)`, tid, f.a, f.b); err != nil {
					return err
				}
				return write(tx, tid)
			})
			if sqlState(err) != "23514" {
				t.Fatalf("commit err = %v, want check_violation from the balanced trigger", err)
			}
		})
	}
}

func TestReconcileDetectsCorruption(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	r, err := f.st.Reconcile(ctx)
	if err != nil || !r.OK() {
		t.Fatalf("clean ledger: %v %s", err, r)
	}
	// Corrupt a balance behind the ledger's back (balances are not append-only).
	if _, err := f.db.Pool.Exec(ctx, `UPDATE accounts SET balance = balance + 7 WHERE id = $1`, f.a); err != nil {
		t.Fatal(err)
	}
	r, err = f.st.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.OK() || len(r.BalanceMismatches) != 1 || r.BalanceMismatches[0].AccountID != f.a ||
		r.BalanceMismatches[0].StoredBalance != 107 || r.BalanceMismatches[0].EntriesSum != 100 || r.TotalBalance != 7 {
		t.Fatalf("corruption not reported precisely: %s", r)
	}
	if !strings.Contains(r.String(), "MISMATCH account="+f.a.String()) {
		t.Errorf("report text: %s", r)
	}
}

func TestSQLInjectionStringsAreData(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	st := store.New(db.Pool)
	ctx := context.Background()
	evil := "o'brien'); drop table users; --@example.com"
	u, err := st.CreateUser(ctx, evil, "x' OR '1'='1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.GetUserByEmail(ctx, evil)
	if err != nil || got.ID != u.ID || got.PasswordHash != "x' OR '1'='1" {
		t.Fatalf("round trip failed: %+v %v", got, err)
	}
	if _, err := st.GetUserByEmail(ctx, "' OR '1'='1"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Fatalf("injection string matched a row: %v", err)
	}
	var tables int
	db.Pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'users'`).Scan(&tables) //nolint:errcheck
	if tables != 1 {
		t.Fatal("users table is gone")
	}
}

// TestNoCodeMutatesLedgerHistory scans every non-test Go file: there must
// be no UPDATE or DELETE statement against ledger_entries or transfers, and
// no SQL built with fmt.Sprintf (all values go through $N placeholders).
func TestNoCodeMutatesLedgerHistory(t *testing.T) {
	t.Parallel()
	mutate := regexp.MustCompile(`(?i)(UPDATE\s+(ledger_entries|transfers)\b|DELETE\s+FROM\s+(ledger_entries|transfers)\b)`)
	sprintfSQL := regexp.MustCompile(`(?i)fmt\.Sprintf\(\s*["` + "`" + `]\s*(SELECT|INSERT|UPDATE|DELETE|WITH)`)
	if !sprintfSQL.MatchString("fmt.Sprintf(\"SELECT * FROM t WHERE id = %s\", x)") {
		t.Fatal("sprintf pattern does not match its own example")
	}
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path) //nolint:gosec // walking our own source tree
		if err != nil {
			return err
		}
		if m := mutate.Find(src); m != nil {
			t.Errorf("%s mutates ledger history: %q", path, m)
		}
		if m := sprintfSQL.Find(src); m != nil {
			t.Errorf("%s builds SQL with fmt.Sprintf: %q", path, m)
		}
		for _, c := range sqlConcatenations(string(src)) {
			t.Errorf("%s concatenates a non-constant into SQL: %q", path, c)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// sqlStringLit matches a Go string literal ("..." or `...`) containing a SQL
// keyword.
var sqlStringLit = regexp.MustCompile("(?is)(\"[^\"\\n]*\\b(?:SELECT|INSERT|UPDATE|DELETE|WHERE|FROM|VALUES|SET)\\b[^\"\\n]*\"|`[^`]*\\b(?:SELECT|INSERT|UPDATE|DELETE|WHERE|FROM|VALUES|SET)\\b[^`]*`)")

// sqlConstants are the only identifiers allowed to be concatenated into SQL:
// fixed column lists, never user input.
var sqlConstants = map[string]bool{"accountColumns": true, "cols": true}

// sqlConcatenations finds `<sql literal> + identifier` or
// `identifier + <sql literal>` where the identifier is not a known constant.
func sqlConcatenations(src string) []string {
	ident := regexp.MustCompile(`^\s*\+\s*([A-Za-z_][A-Za-z0-9_.]*)`)
	identBefore := regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_.]*)\s*\+\s*$`)
	var found []string
	for _, loc := range sqlStringLit.FindAllStringIndex(src, -1) {
		if m := ident.FindStringSubmatch(src[loc[1]:]); m != nil && !sqlConstants[m[1]] {
			found = append(found, src[loc[0]:loc[1]]+" + "+m[1])
		}
		if m := identBefore.FindStringSubmatch(src[max(0, loc[0]-80):loc[0]]); m != nil && !sqlConstants[m[1]] {
			found = append(found, m[1]+" + "+src[loc[0]:loc[1]])
		}
	}
	return found
}

func TestSQLConcatenationDetector(t *testing.T) {
	t.Parallel()
	bad := []string{
		`q := "SELECT * FROM users WHERE email = '" + email + "'"`,
		"q := `DELETE FROM accounts WHERE id = ` + id",
		`q := prefix + "SELECT 1 FROM users"`,
	}
	for _, src := range bad {
		if len(sqlConcatenations(src)) == 0 {
			t.Errorf("not detected: %s", src)
		}
	}
	good := []string{
		"q := `SELECT ` + accountColumns + ` FROM accounts WHERE id = $1`",
		`log("selected " + name)`,
	}
	for _, src := range good {
		if got := sqlConcatenations(src); len(got) != 0 {
			t.Errorf("false positive on %s: %v", src, got)
		}
	}
}
