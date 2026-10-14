package ledger_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/ledger"
)

func TestTransferDoubleEntry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 10_000)

	res, err := e.transfer(u, a, b, 2_500, uuid.NewString())
	if err != nil || res.Status != http.StatusCreated {
		t.Fatalf("status %d err %v body %s", res.Status, err, res.Body)
	}
	if got := e.balance(a); got != 7_500 {
		t.Errorf("source balance = %d, want 7500", got)
	}
	if got := e.balance(b); got != 2_500 {
		t.Errorf("destination balance = %d, want 2500", got)
	}

	// Exactly two entries for the transfer, -amount and +amount, summing to 0.
	var n, sum, debit, credit int64
	err = e.db.Pool.QueryRow(context.Background(), `
		SELECT count(*), sum(amount),
		       sum(amount) FILTER (WHERE account_id = $1), sum(amount) FILTER (WHERE account_id = $2)
		  FROM ledger_entries WHERE transfer_id = (SELECT id FROM transfers WHERE kind = 'transfer')`, a, b).
		Scan(&n, &sum, &debit, &credit)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || sum != 0 || debit != -2_500 || credit != 2_500 {
		t.Errorf("entries: n=%d sum=%d debit=%d credit=%d", n, sum, debit, credit)
	}
	// The deposit is double-entry too: the system account is debited.
	if got := e.balance(ledger.SystemAccountID); got != -10_000 {
		t.Errorf("system account balance = %d, want -10000", got)
	}
	c := e.counts()
	if c.outbox != 2 {
		t.Errorf("outbox events = %d, want 2 (deposit + transfer)", c.outbox)
	}
	e.mustReconcile()
}

func TestTransferBusinessRules(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, stranger := e.user(), e.user()
	a, b := e.account(owner), e.account(owner)
	strangers := e.account(stranger)
	e.fund(owner, a, 1_000)

	cases := []struct {
		name     string
		user     uuid.UUID
		from, to uuid.UUID
		amount   int64
		wantErr  error  // returned as error (not stored)
		wantCode string // stored 422 outcome
	}{
		{name: "self transfer", user: owner, from: a, to: a, amount: 1, wantErr: ledger.ErrSameAccount},
		{name: "amount over per-transaction max", user: owner, from: a, to: b, amount: e.cfg.MaxTransferPaise + 1, wantErr: ledger.ErrAmountExceedsLimit},
		{name: "zero amount", user: owner, from: a, to: b, amount: 0, wantErr: ledger.ErrAmountNotPositive},
		{name: "source missing", user: owner, from: uuid.New(), to: b, amount: 1, wantErr: ledger.ErrSourceAccountNotFound},
		{name: "destination missing", user: owner, from: a, to: uuid.New(), amount: 1, wantErr: ledger.ErrDestinationAccountNotFound},
		{name: "source owned by someone else is 404 not 403", user: stranger, from: a, to: strangers, amount: 1, wantErr: ledger.ErrSourceAccountNotFound},
		{name: "system account is not a destination", user: owner, from: a, to: ledger.SystemAccountID, amount: 1, wantErr: ledger.ErrDestinationAccountNotFound},
		{name: "one paisa over balance", user: owner, from: a, to: b, amount: 1_001, wantCode: "insufficient_funds"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before, balA, balB := e.counts(), e.balance(a), e.balance(b)
			res, err := e.transfer(c.user, c.from, c.to, c.amount, uuid.NewString())
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
				if after := e.counts(); after != before {
					t.Fatalf("rejected request changed rows: %+v -> %+v (key must not be stored either)", before, after)
				}
			} else {
				if err != nil || res.Status != http.StatusUnprocessableEntity || errorCode(t, res.Body) != c.wantCode {
					t.Fatalf("got status %d err %v body %s, want 422 %s", res.Status, err, res.Body, c.wantCode)
				}
				after := e.counts()
				// Zero side effects except the stored idempotency outcome.
				if after.transfers != before.transfers || after.entries != before.entries || after.outbox != before.outbox || after.keys != before.keys+1 {
					t.Fatalf("failed transfer had side effects: %+v -> %+v", before, after)
				}
			}
			if e.balance(a) != balA || e.balance(b) != balB {
				t.Fatal("balances changed")
			}
		})
	}

	// Exact balance: allowed, leaves exactly zero.
	res, err := e.transfer(owner, a, b, 1_000, uuid.NewString())
	if err != nil || res.Status != http.StatusCreated {
		t.Fatalf("exact-balance transfer: %d %v %s", res.Status, err, res.Body)
	}
	if e.balance(a) != 0 || e.balance(b) != 1_000 {
		t.Fatalf("balances after exact transfer: %d, %d", e.balance(a), e.balance(b))
	}
	e.mustReconcile()
}

func TestFrozenAndClosedAccounts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	for _, status := range []string{ledger.StatusFrozen, ledger.StatusClosed} {
		for _, side := range []string{"source", "destination"} {
			t.Run(status+" "+side, func(t *testing.T) {
				a, b := e.account(u), e.account(u)
				e.fund(u, a, 500)
				target := a
				if side == "destination" {
					target = b
				}
				e.exec(`UPDATE accounts SET status = $2 WHERE id = $1`, target, status)
				before := e.counts()

				res, err := e.transfer(u, a, b, 100, uuid.NewString())
				want := "account_" + status
				if err != nil || res.Status != http.StatusUnprocessableEntity || errorCode(t, res.Body) != want {
					t.Fatalf("got %d %v %s, want 422 %s", res.Status, err, res.Body, want)
				}
				if after := e.counts(); after.transfers != before.transfers || after.entries != before.entries {
					t.Fatal("transfer touching a non-active account wrote rows")
				}
				if side == "destination" {
					// Deposits into a frozen/closed account are refused too.
					dres, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: u, AccountID: b, Amount: 1, IdempotencyKey: uuid.NewString()})
					if err != nil || dres.Status != http.StatusUnprocessableEntity || errorCode(t, dres.Body) != want {
						t.Fatalf("deposit into %s account: %d %v %s", status, dres.Status, err, dres.Body)
					}
				}
			})
		}
	}
	e.mustReconcile()
}

func TestBalanceLimitAndOverflow(t *testing.T) {
	t.Parallel()

	t.Run("per-account maximum balance", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(c *ledger.Config) { c.MaxBalancePaise = 1_000; c.MaxTransferPaise = 1_000 })
		u := e.user()
		a := e.account(u)
		e.fund(u, a, 1_000) // exactly at the limit: allowed
		res, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: u, AccountID: a, Amount: 1, IdempotencyKey: uuid.NewString()})
		if err != nil || res.Status != http.StatusUnprocessableEntity || errorCode(t, res.Body) != "balance_limit_exceeded" {
			t.Fatalf("got %d %v %s", res.Status, err, res.Body)
		}
		if e.balance(a) != 1_000 {
			t.Fatal("balance changed")
		}
	})

	t.Run("near int64 max never wraps", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(c *ledger.Config) { c.MaxBalancePaise = math.MaxInt64; c.MaxTransferPaise = math.MaxInt64 })
		u := e.user()
		a := e.account(u)
		e.fund(u, a, math.MaxInt64-10)
		res, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: u, AccountID: a, Amount: 11, IdempotencyKey: uuid.NewString()})
		if err != nil || res.Status != http.StatusUnprocessableEntity || errorCode(t, res.Body) != "amount_overflow" {
			t.Fatalf("got %d %v %s", res.Status, err, res.Body)
		}
		if got := e.balance(a); got != math.MaxInt64-10 {
			t.Fatalf("balance = %d: must be unchanged, never wrapped negative", got)
		}
		e.fund(u, a, 10) // exactly MaxInt64 is fine
		if got := e.balance(a); got != math.MaxInt64 {
			t.Fatalf("balance = %d, want MaxInt64", got)
		}
		e.mustReconcile()
	})
}

func TestGetTransferVisibility(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	alice, bob, eve := e.user(), e.user(), e.user()
	a, b := e.account(alice), e.account(bob)
	e.fund(alice, a, 100)
	res, err := e.transfer(alice, a, b, 40, uuid.NewString())
	if err != nil || res.Status != http.StatusCreated {
		t.Fatal(res.Status, err)
	}
	var id uuid.UUID
	e.db.Pool.QueryRow(context.Background(), `SELECT id FROM transfers WHERE kind = 'transfer'`).Scan(&id) //nolint:errcheck

	for _, u := range []uuid.UUID{alice, bob} { // sender and recipient may see it
		if _, err := e.svc.GetTransfer(context.Background(), u, id); err != nil {
			t.Errorf("participant cannot see transfer: %v", err)
		}
	}
	if _, err := e.svc.GetTransfer(context.Background(), eve, id); !errors.Is(err, ledger.ErrTransferNotFound) {
		t.Errorf("stranger: err = %v, want ErrTransferNotFound", err)
	}
	if _, err := e.svc.GetAccount(context.Background(), eve, a); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Errorf("stranger reading account: err = %v, want ErrAccountNotFound", err)
	}
	if _, err := e.svc.ListEntries(context.Background(), eve, a, 10, ""); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Errorf("stranger reading entries: err = %v, want ErrAccountNotFound", err)
	}
}

// TestStrangerCannotHoldYourAccountLock is the regression test for a review
// finding: the source row used to be locked before the ownership check, so a
// stranger who knew your account ID could queue your payments behind their
// failing requests. Here the victim's row is locked by another transaction;
// a stranger's transfer "from" it and deposit "into" it must fail with 404
// immediately instead of waiting for that lock.
func TestStrangerCannotHoldYourAccountLock(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	victim, stranger := e.user(), e.user()
	a := e.account(victim)
	mine := e.account(stranger)
	e.fund(victim, a, 100)

	ctx := context.Background()
	tx, err := e.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, a); err != nil {
		t.Fatal(err)
	}

	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err = e.svc.Transfer(tctx, ledger.TransferInput{UserID: stranger, FromAccountID: a, ToAccountID: mine, Amount: 1, IdempotencyKey: uuid.NewString()})
	if !errors.Is(err, ledger.ErrSourceAccountNotFound) {
		t.Fatalf("err = %v, want ErrSourceAccountNotFound", err)
	}
	_, err = e.svc.Deposit(tctx, ledger.DepositInput{UserID: stranger, AccountID: a, Amount: 1, IdempotencyKey: uuid.NewString()})
	if !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("deposit err = %v, want ErrAccountNotFound", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("took %v: the stranger's requests waited on the victim's row lock", el)
	}
}

func TestDemoAbuseLimits(t *testing.T) {
	t.Parallel()

	t.Run("accounts per user, enforced under concurrency", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(c *ledger.Config) { c.MaxAccountsPerUser = 3 })
		u := e.user()
		var ok, limited atomic.Int64
		runConcurrently(t, 10, 30*time.Second, func(int) {
			_, err := e.svc.CreateAccount(context.Background(), u)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ledger.ErrAccountLimitReached):
				limited.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		})
		if ok.Load() != 3 || limited.Load() != 7 {
			t.Fatalf("created=%d limited=%d, want 3/7", ok.Load(), limited.Load())
		}
	})

	t.Run("daily deposits per user, across wallets, under concurrency", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(c *ledger.Config) { c.DailyDepositLimitPaise = 1_000 })
		u := e.user()
		a, b := e.account(u), e.account(u)
		var ok, limited atomic.Int64
		runConcurrently(t, 20, 30*time.Second, func(i int) {
			acct := a
			if i%2 == 1 {
				acct = b
			}
			res, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: u, AccountID: acct, Amount: 100, IdempotencyKey: uuid.NewString()})
			switch {
			case err != nil:
				t.Errorf("unexpected: %v", err)
			case res.Status == http.StatusCreated:
				ok.Add(1)
			case errorCode(t, res.Body) == "daily_deposit_limit_exceeded":
				limited.Add(1)
			}
		})
		if ok.Load() != 10 || limited.Load() != 10 || e.balance(a)+e.balance(b) != 1_000 {
			t.Fatalf("ok=%d limited=%d total=%d, want 10/10/1000", ok.Load(), limited.Load(), e.balance(a)+e.balance(b))
		}
	})

	t.Run("deposits can be switched off", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(c *ledger.Config) { c.DepositsDisabled = true })
		u := e.user()
		_, err := e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: u, AccountID: e.account(u), Amount: 1, IdempotencyKey: uuid.NewString()})
		if !errors.Is(err, ledger.ErrDepositsDisabled) {
			t.Fatalf("err = %v", err)
		}
	})
}
