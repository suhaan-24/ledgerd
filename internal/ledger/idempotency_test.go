package ledger_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/ledger"
)

func TestIdempotentReplay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 1_000)
	key := uuid.NewString()

	first, err := e.transfer(u, a, b, 300, key)
	if err != nil || first.Status != http.StatusCreated || first.Replayed {
		t.Fatalf("first: %d %v replayed=%v", first.Status, err, first.Replayed)
	}
	for range 3 {
		again, err := e.transfer(u, a, b, 300, key)
		if err != nil {
			t.Fatal(err)
		}
		if !again.Replayed || again.Status != first.Status || !bytes.Equal(again.Body, first.Body) {
			t.Fatalf("replay differs:\nfirst  %d %s\nreplay %d %s", first.Status, first.Body, again.Status, again.Body)
		}
	}
	if e.balance(a) != 700 || e.counts().transfers != 2 { // 1 deposit + 1 transfer
		t.Fatalf("money moved more than once: balance %d, transfers %d", e.balance(a), e.counts().transfers)
	}
}

func TestIdempotencyKeyReusedWithDifferentBody(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b, c := e.account(u), e.account(u), e.account(u)
	e.fund(u, a, 1_000)
	key := uuid.NewString()
	if _, err := e.transfer(u, a, b, 100, key); err != nil {
		t.Fatal(err)
	}
	for name, try := range map[string]func() (ledger.Result, error){
		"different amount":      func() (ledger.Result, error) { return e.transfer(u, a, b, 101, key) },
		"different destination": func() (ledger.Result, error) { return e.transfer(u, a, c, 100, key) },
		"different operation": func() (ledger.Result, error) {
			return e.svc.Deposit(context.Background(), ledger.DepositInput{UserID: u, AccountID: a, Amount: 100, IdempotencyKey: key})
		},
	} {
		if _, err := try(); !errors.Is(err, ledger.ErrIdempotencyKeyReused) {
			t.Errorf("%s: err = %v, want ErrIdempotencyKeyReused (422)", name, err)
		}
	}
	if e.balance(a) != 900 {
		t.Fatalf("balance = %d, want 900", e.balance(a))
	}
}

func TestIdempotencyConcurrentSameKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 1_000)
	key := uuid.NewString()

	const n = 25
	results := make([]ledger.Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = e.transfer(u, a, b, 250, key)
		}()
	}
	close(start)
	wg.Wait()

	originals := 0
	for i := range n {
		if errs[i] != nil {
			// The only acceptable error is "still in progress" (409).
			if !errors.Is(errs[i], ledger.ErrIdempotencyRequestInFlight) {
				t.Fatalf("request %d: %v", i, errs[i])
			}
			continue
		}
		if !results[i].Replayed {
			originals++
		}
		if !bytes.Equal(results[i].Body, results[0].Body) && errs[0] == nil {
			t.Fatalf("request %d got a different body", i)
		}
	}
	if originals != 1 {
		t.Fatalf("%d requests executed the transfer, want exactly 1", originals)
	}
	if e.balance(a) != 750 || e.balance(b) != 250 {
		t.Fatalf("balances %d/%d: transfer happened more than once", e.balance(a), e.balance(b))
	}
	e.mustReconcile()
}

func TestIdempotencyWhatIsStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)

	t.Run("validation failure is not stored; the key can be reused", func(t *testing.T) {
		key := uuid.NewString()
		if _, err := e.transfer(u, a, a, 10, key); !errors.Is(err, ledger.ErrSameAccount) {
			t.Fatalf("err = %v", err)
		}
		if _, err := e.transfer(u, a, uuid.New(), 10, key); !errors.Is(err, ledger.ErrDestinationAccountNotFound) {
			t.Fatalf("err = %v", err)
		}
		e.fund(u, a, 100)
		res, err := e.transfer(u, a, b, 10, key)
		if err != nil || res.Status != http.StatusCreated || res.Replayed {
			t.Fatalf("fixed request with the same key: %d %v replayed=%v", res.Status, err, res.Replayed)
		}
	})

	t.Run("insufficient funds IS stored and replayed even after a top-up", func(t *testing.T) {
		key := uuid.NewString()
		res, err := e.transfer(u, a, b, 1_000_000, key)
		if err != nil || res.Status != http.StatusUnprocessableEntity {
			t.Fatalf("%d %v", res.Status, err)
		}
		e.fund(u, a, 5_000_000)
		again, err := e.transfer(u, a, b, 1_000_000, key)
		if err != nil || !again.Replayed || again.Status != http.StatusUnprocessableEntity || !bytes.Equal(again.Body, res.Body) {
			t.Fatalf("retry after top-up must replay the original 422, got %d replayed=%v %s", again.Status, again.Replayed, again.Body)
		}
	})
}

func TestIdempotencyKeysAreScopedPerUser(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	alice, bob := e.user(), e.user()
	a1, a2 := e.account(alice), e.account(alice)
	b1, b2 := e.account(bob), e.account(bob)
	e.fund(alice, a1, 100)
	e.fund(bob, b1, 100)
	const shared = "same-key-for-both"
	ra, err := e.transfer(alice, a1, a2, 10, shared)
	if err != nil || ra.Status != http.StatusCreated {
		t.Fatal(ra.Status, err)
	}
	rb, err := e.transfer(bob, b1, b2, 20, shared)
	if err != nil || rb.Status != http.StatusCreated || rb.Replayed {
		t.Fatalf("bob's request was treated as alice's: %d %v replayed=%v", rb.Status, err, rb.Replayed)
	}
	if e.balance(a2) != 10 || e.balance(b2) != 20 {
		t.Fatal("wrong balances")
	}
}

func TestIdempotencyKeyExpiryAndCleanup(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *ledger.Config) { c.IdempotencyTTL = 200 * time.Millisecond })
	u := e.user()
	a, b := e.account(u), e.account(u)
	e.fund(u, a, 1_000)
	key := uuid.NewString()
	if _, err := e.transfer(u, a, b, 10, key); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)

	// After expiry the key is free again: even a different body is accepted
	// as a brand-new request (documented: replay protection lasts one TTL).
	res, err := e.transfer(u, a, b, 20, key)
	if err != nil || res.Status != http.StatusCreated || res.Replayed {
		t.Fatalf("expired key: %d %v replayed=%v", res.Status, err, res.Replayed)
	}
	time.Sleep(300 * time.Millisecond)

	n, err := e.st.DeleteExpiredIdempotencyKeys(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 || e.counts().keys != 0 {
		t.Fatalf("cleanup deleted %d, %d keys remain", n, e.counts().keys)
	}
}
