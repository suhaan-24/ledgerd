package ledger_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/suhaan-24/ledgerd/internal/api"
	"github.com/suhaan-24/ledgerd/internal/ledger"
	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/internal/testdb"
)

// env is one isolated database plus a ledger service wired to it.
type env struct {
	t   *testing.T
	db  *testdb.DB
	st  *store.Store
	svc *ledger.Service
	cfg ledger.Config
}

func defaultConfig() ledger.Config {
	return ledger.Config{
		MaxTransferPaise: 10_000_000,
		MaxBalancePaise:  1_000_000_000,
		IdempotencyTTL:   24 * time.Hour,
		MaxRetries:       3,
		CursorKey:        []byte("test-cursor-key-0123456789abcdef"),
	}
}

func newEnv(t *testing.T, mods ...func(*ledger.Config)) *env {
	t.Helper()
	db := testdb.New(t)
	st := store.New(db.Pool)
	cfg := defaultConfig()
	for _, m := range mods {
		m(&cfg)
	}
	return &env{t: t, db: db, st: st, cfg: cfg, svc: ledger.NewService(st, cfg, api.EncodeOutcome)}
}

// withStore rebuilds the service on top of a (wrapped) store.
func (e *env) withStore(s ledger.Store) *ledger.Service {
	return ledger.NewService(s, e.cfg, api.EncodeOutcome)
}

func (e *env) user() uuid.UUID {
	e.t.Helper()
	u, err := e.st.CreateUser(context.Background(), fmt.Sprintf("u-%s@example.com", uuid.NewString()[:8]), "not-a-real-hash")
	if err != nil {
		e.t.Fatal(err)
	}
	return u.ID
}

func (e *env) account(user uuid.UUID) uuid.UUID {
	e.t.Helper()
	a, err := e.svc.CreateAccount(context.Background(), user)
	if err != nil {
		e.t.Fatal(err)
	}
	return a.ID
}

func (e *env) fund(user, acct uuid.UUID, amount int64) {
	e.t.Helper()
	res, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: user, AccountID: acct, Amount: amount, IdempotencyKey: uuid.NewString()})
	if err != nil || res.Status != http.StatusCreated {
		e.t.Fatalf("fund: status %d err %v body %s", res.Status, err, res.Body)
	}
}

func (e *env) transfer(user, from, to uuid.UUID, amount int64, key string) (ledger.Result, error) {
	return e.svc.Transfer(context.Background(), ledger.TransferInput{
		UserID: user, FromAccountID: from, ToAccountID: to, Amount: amount, IdempotencyKey: key,
	})
}

func (e *env) balance(id uuid.UUID) int64 {
	e.t.Helper()
	var b int64
	if err := e.db.Pool.QueryRow(context.Background(), `SELECT balance FROM accounts WHERE id = $1`, id).Scan(&b); err != nil {
		e.t.Fatal(err)
	}
	return b
}

// counts returns the row counts that a failed operation must leave unchanged.
type counts struct{ transfers, entries, outbox, keys int }

func (e *env) counts() counts {
	e.t.Helper()
	var c counts
	err := e.db.Pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM transfers), (SELECT count(*) FROM ledger_entries),
		(SELECT count(*) FROM outbox_events), (SELECT count(*) FROM idempotency_keys)`).
		Scan(&c.transfers, &c.entries, &c.outbox, &c.keys)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mustReconcile() {
	e.t.Helper()
	r, err := e.st.Reconcile(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if !r.OK() {
		e.t.Fatalf("reconciliation failed: %s", r)
	}
}

// errorCode extracts the error code from a stored response body.
func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var b struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return b.Error.Code
}

// ---- fault injection ----

// faultyStore wraps the real store and lets a test inject an error (or a
// side effect) before selected operations inside a transaction.
type faultyStore struct {
	ledger.Store
	mu    sync.Mutex
	fault func(op string) error
}

func (f *faultyStore) WithTx(ctx context.Context, fn func(ledger.Tx) error) error {
	return f.Store.WithTx(ctx, func(tx ledger.Tx) error { return fn(&faultyTx{Tx: tx, f: f}) })
}

func (f *faultyStore) inject(op string) error {
	f.mu.Lock()
	fn := f.fault
	f.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(op)
}

type faultyTx struct {
	ledger.Tx
	f *faultyStore
}

func (t *faultyTx) LockAccount(ctx context.Context, id uuid.UUID) (ledger.Account, error) {
	if err := t.f.inject("LockAccount"); err != nil {
		return ledger.Account{}, err
	}
	return t.Tx.LockAccount(ctx, id)
}

func (t *faultyTx) InsertEntry(ctx context.Context, e ledger.Entry) (ledger.Entry, error) {
	if err := t.f.inject("InsertEntry"); err != nil {
		return ledger.Entry{}, err
	}
	return t.Tx.InsertEntry(ctx, e)
}

func (t *faultyTx) InsertOutboxEvent(ctx context.Context, ev ledger.OutboxEvent) error {
	if err := t.f.inject("InsertOutboxEvent"); err != nil {
		return err
	}
	return t.Tx.InsertOutboxEvent(ctx, ev)
}

// terminateOtherBackends kills every other connection to the test database,
// simulating the database dropping connections mid-request.
func terminateOtherBackends(t *testing.T, url string) {
	t.Helper()
	c, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	if _, err := c.Exec(context.Background(),
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()`); err != nil {
		t.Fatal(err)
	}
}
