// Package apperr defines the error type that crosses the boundary from the
// domain packages (auth, ledger) to the HTTP layer.
//
// Domain code says WHAT went wrong (a Kind plus a stable Code); only
// internal/api decides which HTTP status that becomes. That keeps net/http
// out of the business logic and gives every error a machine-readable code.
package apperr

// Kind classifies an error by how the caller should react.
type Kind int

const (
	// KindInvalid: the request itself is malformed (HTTP 400).
	KindInvalid Kind = iota + 1
	// KindUnauthorized: missing or bad credentials (401).
	KindUnauthorized
	// KindNotFound: the resource does not exist, or the caller may not know it exists (404).
	KindNotFound
	// KindConflict: clashes with existing state, e.g. email taken (409).
	KindConflict
	// KindUnprocessable: well-formed but breaks a business rule, e.g. insufficient funds (422).
	KindUnprocessable
	// KindUnavailable: temporary infrastructure problem; safe to retry later (503).
	KindUnavailable
)

// Error is a domain error with a stable code.
type Error struct {
	Kind    Kind
	Code    string // stable, machine-readable, e.g. "insufficient_funds"
	Message string // human-readable
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// New creates an Error. Package-level sentinels made with New can be matched
// with errors.Is (pointer identity); any Error can be extracted with errors.As.
func New(kind Kind, code, message string) *Error {
	return &Error{Kind: kind, Code: code, Message: message}
}

// Infrastructure errors shared by every package.
var (
	ErrDBUnavailable = New(KindUnavailable, "db_unavailable", "the database is temporarily unavailable; retry later")
	ErrTimeout       = New(KindUnavailable, "timeout", "the operation timed out; retry later")
	ErrContention    = New(KindUnavailable, "contention", "the request conflicted with concurrent requests; retry later")
	ErrCanceled      = New(KindUnavailable, "canceled", "the request was canceled")
)
