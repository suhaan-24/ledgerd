// Package ledger holds the business rules: how money moves, what must be
// true before it moves, and how retries are made safe. It knows nothing about
// HTTP or SQL; it talks to storage through the Store interface below, which
// internal/store implements and tests can wrap to inject faults.
package ledger

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// SystemAccountID is the "outside world" account seeded by migration 000002.
// Deposits are transfers FROM this account, so even top-ups are double-entry
// and the sum of every balance in the database is always exactly zero. It is
// the only account allowed to go negative (its negative balance is the total
// money that has entered the system).
var SystemAccountID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// Account statuses. Frozen and closed accounts can neither send nor receive.
const (
	StatusActive = "active"
	StatusFrozen = "frozen"
	StatusClosed = "closed"
)

// Transfer kinds.
const (
	KindDeposit  = "deposit"
	KindTransfer = "transfer"
)

// Account is a wallet. UserID is nil only for the system account.
type Account struct {
	ID        uuid.UUID
	UserID    *uuid.UUID
	Balance   int64 // paise
	Currency  string
	Status    string
	CreatedAt time.Time
}

// Transfer is one movement of money; it always owns exactly two entries.
type Transfer struct {
	ID            uuid.UUID
	Kind          string
	FromAccountID uuid.UUID
	ToAccountID   uuid.UUID
	Amount        int64 // paise, always > 0
	CreatedAt     time.Time
}

// Entry is one side of a transfer. Amount is negative for the debited
// account and positive for the credited one; the two entries of a transfer
// sum to zero. BalanceAfter is the account balance right after this entry.
type Entry struct {
	ID           uuid.UUID
	TransferID   uuid.UUID
	AccountID    uuid.UUID
	Amount       int64
	BalanceAfter int64
	CreatedAt    time.Time
}

// OutboxEvent is a notification written in the same transaction as the
// transfer that caused it (the outbox pattern).
type OutboxEvent struct {
	ID          uuid.UUID
	Type        string
	AggregateID uuid.UUID
	Payload     []byte // JSON
}

// IdempotencyClaim describes a request that wants to own an idempotency key.
type IdempotencyClaim struct {
	UserID      uuid.UUID
	Key         string
	RequestHash []byte // SHA-256 of method, path and canonical body
	TTL         time.Duration
}

// StoredResponse is the response saved under an idempotency key.
type StoredResponse struct {
	RequestHash []byte
	Status      int
	Body        []byte
}

// EntryCursor marks a position in an account's entry history.
type EntryCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// Store is everything the ledger needs from persistence. Defined here, by
// the consumer, so the ledger does not import the SQL package and tests can
// substitute or wrap it.
type Store interface {
	// WithTx runs fn inside one database transaction, committing if fn
	// returns nil and rolling back otherwise (including on panic and on
	// context cancellation).
	WithTx(ctx context.Context, fn func(Tx) error) error

	// CreateAccount creates an account unless the user already has
	// maxAccounts (0 = no limit), in which case it returns
	// ErrAccountLimitReached. The check and insert are atomic.
	CreateAccount(ctx context.Context, userID uuid.UUID, maxAccounts int) (Account, error)
	GetAccount(ctx context.Context, id uuid.UUID) (Account, error)
	ListAccounts(ctx context.Context, userID uuid.UUID) ([]Account, error)
	GetTransfer(ctx context.Context, id uuid.UUID) (Transfer, error)
	// ListEntries returns up to limit entries of the account, newest first,
	// strictly older than after (or from the newest when after is nil).
	ListEntries(ctx context.Context, accountID uuid.UUID, after *EntryCursor, limit int) ([]Entry, error)
}

// Tx is the set of operations available inside a transaction.
type Tx interface {
	// ClaimIdempotencyKey inserts the key. If a live (unexpired) record for
	// (user, key) already exists it returns that record instead and claims
	// nothing. A concurrent claim of the same key blocks until the other
	// transaction commits or rolls back.
	ClaimIdempotencyKey(ctx context.Context, c IdempotencyClaim) (existing *StoredResponse, err error)
	SaveIdempotencyResponse(ctx context.Context, userID uuid.UUID, key string, status int, body []byte) error

	// LockUser takes the user's row lock, serialising that user's deposits.
	LockUser(ctx context.Context, userID uuid.UUID) error
	// DepositedSince sums deposits into the user's accounts within window.
	DepositedSince(ctx context.Context, userID uuid.UUID, window time.Duration) (int64, error)

	// LockAccount reads the account with SELECT ... FOR UPDATE.
	LockAccount(ctx context.Context, id uuid.UUID) (Account, error)
	SetBalance(ctx context.Context, id uuid.UUID, balance int64) error
	InsertTransfer(ctx context.Context, t Transfer) (Transfer, error)
	InsertEntry(ctx context.Context, e Entry) (Entry, error)
	InsertOutboxEvent(ctx context.Context, e OutboxEvent) error
}
