package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/apperr"
	"github.com/suhaan-24/ledgerd/internal/ledger"
)

// runConcurrently runs fn in n goroutines released at the same instant and
// fails the test if they have not all finished within limit (which is how a
// Go-level deadlock would show up).
func runConcurrently(t *testing.T, n int, limit time.Duration, fn func(i int)) {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn(i)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	close(start)
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("goroutines still running after %v: deadlock?", limit)
	}
}

// TestConcurrentRandomTransfers is the headline invariant test: 100
// goroutines doing random transfers among 5 accounts at once.
func TestConcurrentRandomTransfers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	accounts := make([]uuid.UUID, 5)
	const initial = 1_000_000
	for i := range accounts {
		accounts[i] = e.account(u)
		e.fund(u, accounts[i], initial)
	}

	const goroutines, perGoroutine = 100, 20
	var ok, insufficient atomic.Int64
	var unexpected sync.Map
	runConcurrently(t, goroutines, 2*time.Minute, func(i int) {
		r := rand.New(rand.NewPCG(uint64(i), 42)) //nolint:gosec // deterministic test data
		for range perGoroutine {
			from := accounts[r.IntN(len(accounts))]
			to := accounts[r.IntN(len(accounts))]
			if from == to {
				continue
			}
			res, err := e.transfer(u, from, to, int64(1+r.IntN(400_000)), uuid.NewString())
			switch {
			case err != nil:
				unexpected.Store(err.Error(), true)
			case res.Status == http.StatusCreated:
				ok.Add(1)
			case res.Status == http.StatusUnprocessableEntity && errorCode(t, res.Body) == "insufficient_funds":
				insufficient.Add(1)
			default:
				unexpected.Store(fmt.Sprintf("%d %s", res.Status, res.Body), true)
			}
		}
	})
	unexpected.Range(func(k, _ any) bool { t.Errorf("unexpected outcome: %v", k); return true })

	// 1. Money is conserved.
	var total int64
	for _, a := range accounts {
		b := e.balance(a)
		if b < 0 { // 2. Nothing is negative.
			t.Errorf("account %s has negative balance %d", a, b)
		}
		total += b
	}
	if total != initial*int64(len(accounts)) {
		t.Errorf("total = %d, want %d: money was created or destroyed", total, initial*len(accounts))
	}
	// 3. Every committed transfer has exactly two entries summing to zero,
	//    and every balance equals the sum of its entries.
	e.mustReconcile()
	var committed int64
	e.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM transfers WHERE kind = 'transfer'`).Scan(&committed) //nolint:errcheck
	if committed != ok.Load() {
		t.Errorf("transfers in DB = %d, successful responses = %d", committed, ok.Load())
	}
	// 4. Lock ordering means Postgres never had to break a deadlock.
	if _, deadlocks := e.svc.Stats(); deadlocks != 0 {
		t.Errorf("deadlocks detected: %d", deadlocks)
	}
	t.Logf("succeeded=%d insufficient_funds=%d", ok.Load(), insufficient.Load())
	if ok.Load() == 0 {
		t.Fatal("no transfer succeeded; the test proved nothing")
	}
}

// TestOppositeTransfersDoNotDeadlock hammers A->B and B->A at the same time.
// Without ascending-ID lock ordering this deadlocks almost immediately.
func TestOppositeTransfersDoNotDeadlock(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *ledger.Config) { c.MaxRetries = 0 }) // a deadlock would surface as an error
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 100_000)
	e.fund(u, b, 100_000)

	var failures atomic.Int64
	runConcurrently(t, 60, time.Minute, func(i int) {
		from, to := a, b
		if i%2 == 1 {
			from, to = b, a
		}
		for range 25 {
			res, err := e.transfer(u, from, to, 1, uuid.NewString())
			if err != nil || res.Status != http.StatusCreated {
				failures.Add(1)
			}
		}
	})
	if failures.Load() != 0 {
		t.Fatalf("%d transfers failed", failures.Load())
	}
	retries, deadlocks := e.svc.Stats()
	if deadlocks != 0 || retries != 0 {
		t.Fatalf("deadlocks=%d retries=%d, want 0/0", deadlocks, retries)
	}
	if e.balance(a)+e.balance(b) != 200_000 {
		t.Fatal("money not conserved")
	}
	e.mustReconcile()
}

// TestConcurrentOverdraft: 50 concurrent withdrawals of 30 from a balance of
// 1000. Exactly floor(1000/30) = 33 may succeed, leaving 10.
func TestConcurrentOverdraft(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	src, dst := e.account(u), e.account(u)
	e.fund(u, src, 1_000)

	var ok, insufficient atomic.Int64
	runConcurrently(t, 50, time.Minute, func(int) {
		res, err := e.transfer(u, src, dst, 30, uuid.NewString())
		switch {
		case err != nil:
			t.Errorf("unexpected error: %v", err)
		case res.Status == http.StatusCreated:
			ok.Add(1)
		case res.Status == http.StatusUnprocessableEntity:
			insufficient.Add(1)
		}
	})
	if ok.Load() != 33 || insufficient.Load() != 17 {
		t.Fatalf("succeeded=%d insufficient=%d, want 33/17", ok.Load(), insufficient.Load())
	}
	if e.balance(src) != 10 || e.balance(dst) != 990 {
		t.Fatalf("balances %d/%d, want 10/990", e.balance(src), e.balance(dst))
	}
	e.mustReconcile()
}

// TestPropertyRandomOperations: random sequences of deposits and transfers
// (including invalid ones) checked step by step against an in-memory model,
// then the full invariants. Several seeds; any failure prints its seed.
func TestPropertyRandomOperations(t *testing.T) {
	t.Parallel()
	for _, seed := range []uint64{1, 2, 3, 4} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(c *ledger.Config) { c.MaxBalancePaise = 50_000; c.MaxTransferPaise = 20_000 })
			r := rand.New(rand.NewPCG(seed, seed)) //nolint:gosec // deterministic test data
			users := []uuid.UUID{e.user(), e.user()}
			type acct struct {
				id    uuid.UUID
				owner uuid.UUID
			}
			var accts []acct
			model := map[uuid.UUID]int64{}
			for i := range 4 {
				o := users[i%2]
				id := e.account(o)
				accts = append(accts, acct{id, o})
				model[id] = 0
			}

			for step := range 250 {
				amount := int64(1 + r.IntN(25_000)) // sometimes above the 20k per-tx max
				if r.IntN(3) == 0 {
					x := accts[r.IntN(len(accts))]
					res, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: x.owner, AccountID: x.id, Amount: amount, IdempotencyKey: uuid.NewString()})
					switch {
					case amount > 20_000:
						if !errors.Is(err, ledger.ErrAmountExceedsLimit) {
							t.Fatalf("step %d: deposit over max: %v", step, err)
						}
					case model[x.id]+amount > 50_000:
						if err != nil || errorCode(t, res.Body) != "balance_limit_exceeded" {
							t.Fatalf("step %d: deposit over balance limit: %d %v", step, res.Status, err)
						}
					default:
						if err != nil || res.Status != http.StatusCreated {
							t.Fatalf("step %d: deposit: %d %v %s", step, res.Status, err, res.Body)
						}
						model[x.id] += amount
					}
				} else {
					from, to := accts[r.IntN(len(accts))], accts[r.IntN(len(accts))]
					caller := users[r.IntN(2)]
					res, err := e.transfer(caller, from.id, to.id, amount, uuid.NewString())
					switch {
					case amount > 20_000: // checked first, before the same-account rule
						if !errors.Is(err, ledger.ErrAmountExceedsLimit) {
							t.Fatalf("step %d: over max: %v", step, err)
						}
					case from.id == to.id:
						if !errors.Is(err, ledger.ErrSameAccount) {
							t.Fatalf("step %d: self transfer: %v", step, err)
						}
					case caller != from.owner:
						if !errors.Is(err, ledger.ErrSourceAccountNotFound) {
							t.Fatalf("step %d: non-owner: %v", step, err)
						}
					case model[from.id] < amount:
						if err != nil || errorCode(t, res.Body) != "insufficient_funds" {
							t.Fatalf("step %d: overdraft: %d %v", step, res.Status, err)
						}
					case model[to.id]+amount > 50_000:
						if err != nil || errorCode(t, res.Body) != "balance_limit_exceeded" {
							t.Fatalf("step %d: dest over limit: %d %v", step, res.Status, err)
						}
					default:
						if err != nil || res.Status != http.StatusCreated {
							t.Fatalf("step %d: transfer: %d %v %s", step, res.Status, err, res.Body)
						}
						model[from.id] -= amount
						model[to.id] += amount
					}
				}
			}
			var modelTotal int64
			for id, want := range model {
				if got := e.balance(id); got != want {
					t.Fatalf("account %s: db %d, model %d", id, got, want)
				}
				modelTotal += want
			}
			if sys := e.balance(ledger.SystemAccountID); sys != -modelTotal {
				t.Fatalf("system account %d, want %d", sys, -modelTotal)
			}
			e.mustReconcile()
		})
	}
}

// ---- fault injection through the Store interface ----

func TestRetriesDeadlockThenSucceeds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 100)

	fs := &faultyStore{Store: e.st}
	var calls atomic.Int64
	fs.fault = func(op string) error {
		if op == "LockAccount" && calls.Add(1) == 1 {
			return fmt.Errorf("injected: %w", ledger.ErrDeadlock)
		}
		return nil
	}
	svc := e.withStore(fs)
	res, err := svc.Transfer(context.Background(), ledger.TransferInput{UserID: u, FromAccountID: a, ToAccountID: b, Amount: 10, IdempotencyKey: uuid.NewString()})
	if err != nil || res.Status != http.StatusCreated {
		t.Fatalf("%d %v", res.Status, err)
	}
	if retries, deadlocks := svc.Stats(); retries != 1 || deadlocks != 1 {
		t.Fatalf("retries=%d deadlocks=%d, want 1/1", retries, deadlocks)
	}
	if e.balance(b) != 10 || e.counts().transfers != 2 {
		t.Fatal("retry did not result in exactly one transfer")
	}
}

func TestRetriesExhaustedIs503NotPartial(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 100)
	before := e.counts()

	fs := &faultyStore{Store: e.st}
	// Fail late, after the first entry was already written, so we also prove
	// the rollback discards partial work.
	fs.fault = func(op string) error {
		if op == "InsertOutboxEvent" {
			return fmt.Errorf("injected: %w", ledger.ErrSerializationFailure)
		}
		return nil
	}
	_, err := e.withStore(fs).Transfer(context.Background(), ledger.TransferInput{UserID: u, FromAccountID: a, ToAccountID: b, Amount: 10, IdempotencyKey: uuid.NewString()})
	if !errors.Is(err, apperr.ErrContention) {
		t.Fatalf("err = %v, want ErrContention (503)", err)
	}
	if after := e.counts(); after != before || e.balance(a) != 100 {
		t.Fatalf("partial write after exhausted retries: %+v -> %+v", before, after)
	}
}

func TestDatabaseDropsMidTransaction(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 100)
	before := e.counts()

	fs := &faultyStore{Store: e.st}
	var once sync.Once
	fs.fault = func(op string) error {
		if op == "InsertEntry" {
			once.Do(func() { terminateOtherBackends(t, e.db.URL) })
		}
		return nil
	}
	_, err := e.withStore(fs).Transfer(context.Background(), ledger.TransferInput{UserID: u, FromAccountID: a, ToAccountID: b, Amount: 10, IdempotencyKey: uuid.NewString()})
	if !errors.Is(err, apperr.ErrDBUnavailable) {
		t.Fatalf("err = %v, want ErrDBUnavailable (503)", err)
	}
	if after := e.counts(); after != before || e.balance(a) != 100 || e.balance(b) != 0 {
		t.Fatalf("partial write after connection loss: %+v -> %+v", before, after)
	}
	// The pool recovers on its own once the database is back.
	res, err := e.transfer(u, a, b, 10, uuid.NewString())
	if err != nil || res.Status != http.StatusCreated {
		t.Fatalf("after recovery: %d %v", res.Status, err)
	}
}

func TestClientCancelRollsBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 100)
	before := e.counts()

	ctx, cancel := context.WithCancel(context.Background())
	fs := &faultyStore{Store: e.st}
	fs.fault = func(op string) error {
		if op == "InsertEntry" {
			cancel() // the client hangs up half-way through the transaction
		}
		return nil
	}
	key := uuid.NewString()
	_, err := e.withStore(fs).Transfer(ctx, ledger.TransferInput{UserID: u, FromAccountID: a, ToAccountID: b, Amount: 10, IdempotencyKey: key})
	if err == nil {
		t.Fatal("expected an error after cancellation")
	}
	if after := e.counts(); after != before || e.balance(a) != 100 {
		t.Fatalf("cancelled transfer committed something: %+v -> %+v", before, after)
	}
	// The key was rolled back too, so the client's retry goes through.
	res, err := e.transfer(u, a, b, 10, key)
	if err != nil || res.Status != http.StatusCreated || res.Replayed {
		t.Fatalf("retry after cancel: %d %v replayed=%v", res.Status, err, res.Replayed)
	}
}

// TestCancelDuringRetryBackoff: the client disconnects while the service is
// sleeping between deadlock retries. The error must be the domain
// "canceled" error (a 503), not a raw context error (which would be a 500),
// and nothing may be written.
func TestCancelDuringRetryBackoff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 100)
	before := e.counts()

	ctx, cancel := context.WithCancel(context.Background())
	fs := &faultyStore{Store: e.st}
	fs.fault = func(op string) error {
		if op == "LockAccount" {
			cancel() // client hangs up; the service is about to back off and retry
			return fmt.Errorf("injected: %w", ledger.ErrDeadlock)
		}
		return nil
	}
	_, err := e.withStore(fs).Transfer(ctx, ledger.TransferInput{UserID: u, FromAccountID: a, ToAccountID: b, Amount: 10, IdempotencyKey: uuid.NewString()})
	if !errors.Is(err, apperr.ErrCanceled) {
		t.Fatalf("err = %v, want apperr.ErrCanceled", err)
	}
	if after := e.counts(); after != before {
		t.Fatalf("rows changed: %+v -> %+v", before, after)
	}
}
