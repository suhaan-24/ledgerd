package ledger

import (
	"errors"

	"github.com/suhaan-24/ledgerd/internal/apperr"
)

// Request validation (400). Detected before any database work.
var (
	ErrSameAccount           = apperr.New(apperr.KindUnprocessable, "same_account", "cannot transfer to the same account")
	ErrAmountExceedsLimit    = apperr.New(apperr.KindUnprocessable, "amount_exceeds_limit", "amount exceeds the per-transaction maximum")
	ErrIdempotencyKeyMissing = apperr.New(apperr.KindInvalid, "idempotency_key_missing", "the Idempotency-Key header is required")
	ErrIdempotencyKeyInvalid = apperr.New(apperr.KindInvalid, "idempotency_key_invalid", "Idempotency-Key must be 1-255 printable ASCII characters without spaces")
	ErrInvalidLimit          = apperr.New(apperr.KindInvalid, "invalid_limit", "limit must be an integer between 1 and 100")
	ErrInvalidCursor         = apperr.New(apperr.KindInvalid, "invalid_cursor", "cursor is malformed, tampered with, or belongs to another account")
	ErrAccountLimitReached   = apperr.New(apperr.KindUnprocessable, "account_limit_reached", "this user already has the maximum number of accounts")
	ErrDepositsDisabled      = apperr.New(apperr.KindUnprocessable, "deposits_disabled", "simulated deposits are disabled on this server")
)

// Lookups (404). An account that exists but belongs to someone else is
// reported exactly like one that does not exist: answering 403 would confirm
// to an attacker that the ID is real.
var (
	ErrAccountNotFound            = apperr.New(apperr.KindNotFound, "account_not_found", "account not found")
	ErrSourceAccountNotFound      = apperr.New(apperr.KindNotFound, "source_account_not_found", "source account not found")
	ErrDestinationAccountNotFound = apperr.New(apperr.KindNotFound, "destination_account_not_found", "destination account not found")
	ErrTransferNotFound           = apperr.New(apperr.KindNotFound, "transfer_not_found", "transfer not found")
)

// Business-rule outcomes (422). These are decided while holding the account
// locks, are stored under the idempotency key, and are replayed verbatim.
var (
	ErrInsufficientFunds          = apperr.New(apperr.KindUnprocessable, "insufficient_funds", "the source account balance is too low")
	ErrSourceAccountFrozen        = apperr.New(apperr.KindUnprocessable, "account_frozen", "the source account is frozen")
	ErrDestinationAccountFrozen   = apperr.New(apperr.KindUnprocessable, "account_frozen", "the destination account is frozen")
	ErrSourceAccountClosed        = apperr.New(apperr.KindUnprocessable, "account_closed", "the source account is closed")
	ErrDestinationAccountClosed   = apperr.New(apperr.KindUnprocessable, "account_closed", "the destination account is closed")
	ErrBalanceLimitExceeded       = apperr.New(apperr.KindUnprocessable, "balance_limit_exceeded", "the destination balance would exceed the per-account maximum")
	ErrIdempotencyKeyReused       = apperr.New(apperr.KindUnprocessable, "idempotency_key_reused", "this Idempotency-Key was already used with a different request")
	ErrDailyDepositLimitExceeded  = apperr.New(apperr.KindUnprocessable, "daily_deposit_limit_exceeded", "deposits in the last 24 hours would exceed the per-user daily limit")
	ErrIdempotencyRequestInFlight = apperr.New(apperr.KindConflict, "request_in_progress", "a request with this Idempotency-Key is still being processed")
)

// ErrNotFound is returned by Store implementations for a missing row.
var ErrNotFound = errors.New("not found")

// Retryable database outcomes. The store wraps the driver error with one of
// these; the service retries the whole transaction a bounded number of times.
var (
	ErrDeadlock             = errors.New("deadlock detected")
	ErrSerializationFailure = errors.New("serialization failure")
)

func isRetryable(err error) bool {
	return errors.Is(err, ErrDeadlock) || errors.Is(err, ErrSerializationFailure)
}

// isStoredOutcome reports whether err is a business decision that should be
// saved under the idempotency key (and so replayed on retry) rather than
// rolled back.
//
// Stored: insufficient funds, frozen/closed, balance limit, overflow. These
// were decided against the real account state at that moment. If we did not
// store them, a client retrying a "failed" payment after a top-up would
// silently turn it into a successful one: one key must mean one outcome.
//
// Not stored: validation errors and 404s. Those never reached a decision
// about money, so the client may fix the request and reuse the key.
func isStoredOutcome(err error) bool {
	var e *apperr.Error
	return errors.As(err, &e) && e.Kind == apperr.KindUnprocessable &&
		e != ErrSameAccount && e != ErrAmountExceedsLimit && e != ErrIdempotencyKeyReused &&
		e != ErrAccountLimitReached && e != ErrDepositsDisabled
}
