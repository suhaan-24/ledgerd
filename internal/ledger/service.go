package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/apperr"
)

// Encoder renders the outcome of a money movement (a Transfer, or a stored
// business error) into the exact HTTP status and body that will be returned
// now AND replayed later under the same idempotency key. The HTTP layer
// supplies it, so this package stays free of net/http.
type Encoder func(t Transfer, err error) (status int, body []byte)

// Config holds the ledger's business limits.
type Config struct {
	MaxTransferPaise int64         // per-transaction maximum
	MaxBalancePaise  int64         // per-account maximum balance
	IdempotencyTTL   time.Duration // how long a key's response is replayed
	MaxRetries       int           // extra attempts after a deadlock/serialization failure
	CursorKey        []byte        // HMAC key for pagination cursors

	// Abuse limits for a public demo (0 = unlimited).
	MaxAccountsPerUser     int   // wallets per user
	DailyDepositLimitPaise int64 // simulated deposits per user per rolling 24h
	DepositsDisabled       bool  // turn simulated top-ups off entirely
}

// Result is what an idempotent operation returns to the HTTP layer.
type Result struct {
	Status   int
	Body     []byte
	Replayed bool // true when served from the idempotency store
}

// Service implements the ledger's use cases.
type Service struct {
	store  Store
	cfg    Config
	encode Encoder
	cursor cursorCodec

	retries   atomic.Int64
	deadlocks atomic.Int64
}

// NewService wires a Service.
func NewService(store Store, cfg Config, encode Encoder) *Service {
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	return &Service{store: store, cfg: cfg, encode: encode, cursor: cursorCodec{key: cfg.CursorKey}}
}

// Stats exposes counters used by tests and logs.
func (s *Service) Stats() (retries, deadlocks int64) { return s.retries.Load(), s.deadlocks.Load() }

// ---- accounts ----

func (s *Service) CreateAccount(ctx context.Context, userID uuid.UUID) (Account, error) {
	return s.store.CreateAccount(ctx, userID, s.cfg.MaxAccountsPerUser)
}

func (s *Service) ListAccounts(ctx context.Context, userID uuid.UUID) ([]Account, error) {
	return s.store.ListAccounts(ctx, userID)
}

// GetAccount returns the account only if userID owns it.
func (s *Service) GetAccount(ctx context.Context, userID, id uuid.UUID) (Account, error) {
	a, err := s.store.GetAccount(ctx, id)
	if errors.Is(err, ErrNotFound) || (err == nil && !ownedBy(a, userID)) {
		return Account{}, ErrAccountNotFound
	}
	return a, err
}

// GetTransfer returns the transfer if userID owns either side of it.
func (s *Service) GetTransfer(ctx context.Context, userID, id uuid.UUID) (Transfer, error) {
	t, err := s.store.GetTransfer(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Transfer{}, ErrTransferNotFound
	}
	if err != nil {
		return Transfer{}, err
	}
	for _, accID := range []uuid.UUID{t.FromAccountID, t.ToAccountID} {
		a, err := s.store.GetAccount(ctx, accID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Transfer{}, err
		}
		if err == nil && ownedBy(a, userID) {
			return t, nil
		}
	}
	return Transfer{}, ErrTransferNotFound
}

// EntriesPage is one page of an account's history, newest first.
type EntriesPage struct {
	Entries    []Entry
	NextCursor string // empty on the last page
}

// ListEntries returns a page of the account's ledger entries.
func (s *Service) ListEntries(ctx context.Context, userID, accountID uuid.UUID, limit int, cursor string) (EntriesPage, error) {
	if limit < 1 || limit > MaxPageLimit {
		return EntriesPage{}, ErrInvalidLimit
	}
	if _, err := s.GetAccount(ctx, userID, accountID); err != nil {
		return EntriesPage{}, err
	}
	var after *EntryCursor
	if cursor != "" {
		c, err := s.cursor.decode(accountID, cursor)
		if err != nil {
			return EntriesPage{}, err
		}
		after = c
	}
	// Ask for one extra row: if it comes back, there is a next page.
	entries, err := s.store.ListEntries(ctx, accountID, after, limit+1)
	if err != nil {
		return EntriesPage{}, err
	}
	page := EntriesPage{Entries: entries}
	if len(entries) > limit {
		page.Entries = entries[:limit]
		last := page.Entries[limit-1]
		page.NextCursor = s.cursor.encode(accountID, EntryCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	return page, nil
}

// ---- money movement ----

// TransferInput is a validated transfer request.
type TransferInput struct {
	UserID         uuid.UUID
	FromAccountID  uuid.UUID
	ToAccountID    uuid.UUID
	Amount         int64
	IdempotencyKey string
}

// DepositInput is a validated (simulated) top-up request.
type DepositInput struct {
	UserID         uuid.UUID
	AccountID      uuid.UUID
	Amount         int64
	IdempotencyKey string
}

// Transfer moves money between two accounts, exactly once per idempotency key.
func (s *Service) Transfer(ctx context.Context, in TransferInput) (Result, error) {
	if err := s.checkCommon(in.Amount, in.IdempotencyKey); err != nil {
		return Result{}, err
	}
	if in.FromAccountID == in.ToAccountID {
		return Result{}, ErrSameAccount
	}
	// Check ownership with a plain read BEFORE taking any lock. Otherwise
	// anyone who knows an account ID could send transfers "from" it and
	// hold its row lock, delaying the owner's real payments. Owners never
	// change, so this unlocked read cannot go stale; the locked re-check in
	// post() stays as defence in depth.
	if err := s.checkOwner(ctx, in.UserID, in.FromAccountID, ErrSourceAccountNotFound); err != nil {
		return Result{}, err
	}
	claim := IdempotencyClaim{
		UserID: in.UserID, Key: in.IdempotencyKey, TTL: s.cfg.IdempotencyTTL,
		RequestHash: transferHash(in.FromAccountID, in.ToAccountID, in.Amount),
	}
	return s.idempotent(ctx, claim, func(tx Tx) (Transfer, error) {
		return s.post(ctx, tx, posting{
			kind: KindTransfer, userID: in.UserID,
			from: in.FromAccountID, to: in.ToAccountID, amount: in.Amount,
		})
	})
}

// Deposit simulates a top-up: a transfer from the system account.
func (s *Service) Deposit(ctx context.Context, in DepositInput) (Result, error) {
	if s.cfg.DepositsDisabled {
		return Result{}, ErrDepositsDisabled
	}
	if err := s.checkCommon(in.Amount, in.IdempotencyKey); err != nil {
		return Result{}, err
	}
	if err := s.checkOwner(ctx, in.UserID, in.AccountID, ErrAccountNotFound); err != nil {
		return Result{}, err
	}
	claim := IdempotencyClaim{
		UserID: in.UserID, Key: in.IdempotencyKey, TTL: s.cfg.IdempotencyTTL,
		RequestHash: depositHash(in.AccountID, in.Amount),
	}
	return s.idempotent(ctx, claim, func(tx Tx) (Transfer, error) {
		if limit := s.cfg.DailyDepositLimitPaise; limit > 0 {
			// Lock the user row first so two concurrent deposits (even into
			// different wallets) cannot both pass the check. Lock order is
			// always user row, then account rows; transfers never lock users.
			if err := tx.LockUser(ctx, in.UserID); err != nil {
				return Transfer{}, err
			}
			deposited, err := tx.DepositedSince(ctx, in.UserID, 24*time.Hour)
			if err != nil {
				return Transfer{}, err
			}
			if total, err := addPaise(deposited, in.Amount); err != nil || total > limit {
				return Transfer{}, ErrDailyDepositLimitExceeded
			}
		}
		return s.post(ctx, tx, posting{
			kind: KindDeposit, userID: in.UserID,
			from: SystemAccountID, to: in.AccountID, amount: in.Amount,
		})
	})
}

// checkOwner returns notFound unless userID owns the account.
func (s *Service) checkOwner(ctx context.Context, userID, accountID uuid.UUID, notFound error) error {
	a, err := s.store.GetAccount(ctx, accountID)
	if errors.Is(err, ErrNotFound) || (err == nil && !ownedBy(a, userID)) {
		return notFound
	}
	return err
}

func (s *Service) checkCommon(amount int64, key string) error {
	if err := ValidateIdempotencyKey(key); err != nil {
		return err
	}
	if amount <= 0 {
		return ErrAmountNotPositive
	}
	if amount > s.cfg.MaxTransferPaise {
		return ErrAmountExceedsLimit
	}
	return nil
}

// idempotent runs op in a transaction guarded by the idempotency key.
//
// The key is claimed INSIDE the same transaction that moves the money:
//   - If the process crashes mid-way, the key and the transfer roll back
//     together, so there is never a key stuck "in progress".
//   - A second request with the same key blocks on the unique index until
//     the first commits, then reads its stored response: exactly one
//     transfer, and the second caller gets the same answer.
//   - The response is saved in the same commit as the transfer, so a key
//     can never point at a transfer that did not happen, or vice versa.
func (s *Service) idempotent(ctx context.Context, claim IdempotencyClaim, op func(Tx) (Transfer, error)) (Result, error) {
	var res Result
	err := s.withRetry(ctx, func() error {
		res = Result{}
		return s.store.WithTx(ctx, func(tx Tx) error {
			existing, err := tx.ClaimIdempotencyKey(ctx, claim)
			if err != nil {
				return err
			}
			if existing != nil {
				if !bytes.Equal(existing.RequestHash, claim.RequestHash) {
					return ErrIdempotencyKeyReused
				}
				if existing.Status == 0 {
					return ErrIdempotencyRequestInFlight // defensive: never committed without a response
				}
				res = Result{Status: existing.Status, Body: existing.Body, Replayed: true}
				return nil
			}

			t, opErr := op(tx)
			if opErr != nil && !isStoredOutcome(opErr) {
				return opErr // roll back everything, including the key claim
			}
			// Success, or a business decision (e.g. insufficient funds) that
			// wrote nothing but must be remembered under this key.
			status, body := s.encode(t, opErr)
			if err := tx.SaveIdempotencyResponse(ctx, claim.UserID, claim.Key, status, body); err != nil {
				return err
			}
			res = Result{Status: status, Body: body}
			return nil
		})
	})
	return res, err
}

// withRetry retries fn when Postgres aborts the transaction with a deadlock
// or serialization failure. Lock ordering should make deadlocks impossible;
// this is the safety net. Attempts are bounded and spaced with jittered
// exponential backoff, and exhaustion is a 503 the client may retry, never a
// 500 and never a partial result (each attempt is a whole transaction).
func (s *Service) withRetry(ctx context.Context, fn func() error) error {
	backoff := 5 * time.Millisecond
	for attempt := 0; ; attempt++ {
		err := fn()
		if !isRetryable(err) {
			return err
		}
		if errors.Is(err, ErrDeadlock) {
			s.deadlocks.Add(1)
		}
		if attempt >= s.cfg.MaxRetries {
			return contention(err)
		}
		s.retries.Add(1)
		wait := backoff + rand.N(backoff) //nolint:gosec // jitter, not security
		select {
		case <-ctx.Done():
			// Map to a domain error: a raw context error would become a 500.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("%w: %w", apperr.ErrTimeout, ctx.Err())
			}
			return fmt.Errorf("%w: %w", apperr.ErrCanceled, ctx.Err())
		case <-time.After(wait):
		}
		backoff *= 2
	}
}

// contention wraps the last retryable error so logs keep the cause while
// the client sees the stable "contention" code.
func contention(cause error) error {
	return &contentionError{cause: cause}
}

type contentionError struct{ cause error }

func (e *contentionError) Error() string {
	return apperr.ErrContention.Error() + ": " + e.cause.Error()
}
func (e *contentionError) Unwrap() []error {
	return []error{apperr.ErrContention, e.cause}
}

type posting struct {
	kind     string
	userID   uuid.UUID
	from, to uuid.UUID
	amount   int64
}

// post performs the double-entry write. Invariant relied on by idempotent():
// every check happens BEFORE the first write, so returning a stored business
// error never leaves a partial write behind (and the deferred DB trigger
// would reject unbalanced entries at commit anyway).
func (s *Service) post(ctx context.Context, tx Tx, p posting) (Transfer, error) {
	// Lock both rows in ascending ID order. Two opposite transfers (A->B and
	// B->A) then both try to lock min(A,B) first; one waits for the other
	// instead of each holding one lock and waiting for the other's: no
	// deadlock is possible.
	first, second := p.from, p.to
	if bytes.Compare(first[:], second[:]) > 0 {
		first, second = second, first
	}
	locked := make(map[uuid.UUID]*Account, 2)
	for _, id := range []uuid.UUID{first, second} {
		a, err := tx.LockAccount(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return Transfer{}, err
		}
		locked[id] = &a
	}
	src, dst := locked[p.from], locked[p.to]

	// Existence and ownership. For deposits the user must own the
	// destination; for transfers, the source.
	if p.kind == KindDeposit {
		if dst == nil || !ownedBy(*dst, p.userID) {
			return Transfer{}, ErrAccountNotFound
		}
	} else {
		if src == nil || !ownedBy(*src, p.userID) {
			return Transfer{}, ErrSourceAccountNotFound
		}
		if dst == nil || dst.UserID == nil { // the system account is not a valid destination
			return Transfer{}, ErrDestinationAccountNotFound
		}
	}
	if src == nil {
		return Transfer{}, errors.New("system account missing: was migration 000002 applied?")
	}

	if err := checkStatus(*src, ErrSourceAccountFrozen, ErrSourceAccountClosed); err != nil {
		return Transfer{}, err
	}
	if err := checkStatus(*dst, ErrDestinationAccountFrozen, ErrDestinationAccountClosed); err != nil {
		return Transfer{}, err
	}

	isSystem := src.UserID == nil
	if !isSystem && src.Balance < p.amount {
		return Transfer{}, ErrInsufficientFunds
	}
	srcAfter, err := subPaise(src.Balance, p.amount)
	if err != nil {
		return Transfer{}, err
	}
	dstAfter, err := addPaise(dst.Balance, p.amount)
	if err != nil {
		return Transfer{}, err
	}
	if dstAfter > s.cfg.MaxBalancePaise {
		return Transfer{}, ErrBalanceLimitExceeded
	}

	// ---- all checks passed; writes start here ----
	t, err := tx.InsertTransfer(ctx, Transfer{
		ID: newID(), Kind: p.kind, FromAccountID: p.from, ToAccountID: p.to, Amount: p.amount,
	})
	if err != nil {
		return Transfer{}, err
	}
	if err := tx.SetBalance(ctx, src.ID, srcAfter); err != nil {
		return Transfer{}, err
	}
	if err := tx.SetBalance(ctx, dst.ID, dstAfter); err != nil {
		return Transfer{}, err
	}
	// Debit and credit: the two entries sum to exactly zero.
	if _, err := tx.InsertEntry(ctx, Entry{ID: newID(), TransferID: t.ID, AccountID: src.ID, Amount: -p.amount, BalanceAfter: srcAfter}); err != nil {
		return Transfer{}, err
	}
	if _, err := tx.InsertEntry(ctx, Entry{ID: newID(), TransferID: t.ID, AccountID: dst.ID, Amount: p.amount, BalanceAfter: dstAfter}); err != nil {
		return Transfer{}, err
	}
	ev, err := newTransferEvent(t)
	if err != nil {
		return Transfer{}, err
	}
	if err := tx.InsertOutboxEvent(ctx, ev); err != nil {
		return Transfer{}, err
	}
	return t, nil
}

func checkStatus(a Account, frozen, closed error) error {
	switch a.Status {
	case StatusFrozen:
		return frozen
	case StatusClosed:
		return closed
	}
	return nil
}

func ownedBy(a Account, userID uuid.UUID) bool { return a.UserID != nil && *a.UserID == userID }

// newID returns a UUIDv7: random enough to be unguessable in practice, but
// time-ordered, so new rows append to the end of B-tree indexes instead of
// landing on random pages.
func newID() uuid.UUID { return uuid.Must(uuid.NewV7()) }

// EventPayload is the JSON body of an outbox event. EventID is included so
// consumers can deduplicate: delivery is at-least-once.
type EventPayload struct {
	EventID    uuid.UUID     `json:"event_id"`
	Type       string        `json:"type"`
	OccurredAt time.Time     `json:"occurred_at"`
	Data       EventTransfer `json:"data"`
}

// EventTransfer is the transfer as described in an event.
type EventTransfer struct {
	TransferID    uuid.UUID `json:"transfer_id"`
	Kind          string    `json:"kind"`
	FromAccountID uuid.UUID `json:"from_account_id"`
	ToAccountID   uuid.UUID `json:"to_account_id"`
	Amount        int64     `json:"amount"`
	Currency      string    `json:"currency"`
}

func newTransferEvent(t Transfer) (OutboxEvent, error) {
	id := newID()
	typ := t.Kind + ".completed"
	body, err := json.Marshal(EventPayload{
		EventID: id, Type: typ, OccurredAt: t.CreatedAt.UTC(),
		Data: EventTransfer{
			TransferID: t.ID, Kind: t.Kind, FromAccountID: t.FromAccountID,
			ToAccountID: t.ToAccountID, Amount: t.Amount, Currency: "INR",
		},
	})
	if err != nil {
		return OutboxEvent{}, err
	}
	return OutboxEvent{ID: id, Type: typ, AggregateID: t.ID, Payload: body}, nil
}
