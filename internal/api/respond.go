package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/apperr"
	"github.com/suhaan-24/ledgerd/internal/ledger"
)

// errorBody is the single error shape every endpoint returns:
//
//	{"error": {"code": "insufficient_funds", "message": "..."}}
//
// "code" is stable and meant for programs to switch on; "message" is for
// humans and may change wording at any time.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// encodeJSON marshals v followed by a newline. Every response body is
// produced here, including the bodies stored for idempotent replay, so a
// replay is byte-for-byte identical to the original response.
func encodeJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		// Only our own response types are marshalled; they cannot fail.
		panic("api: marshal response: " + err.Error())
	}
	return append(b, '\n')
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeRaw(w, status, encodeJSON(v))
}

func writeRaw(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, status, errorBody{Error: errorDetail{Code: code, Message: message}})
}

// requestError is an HTTP-level problem with the request itself (wrong
// Content-Type, body too large) that has no domain meaning.
type requestError struct {
	status        int
	code, message string
}

func (e *requestError) Error() string { return e.code + ": " + e.message }

func badRequest(code, message string) *requestError {
	return &requestError{status: http.StatusBadRequest, code: code, message: message}
}

var kindStatus = map[apperr.Kind]int{
	apperr.KindInvalid:       http.StatusBadRequest,
	apperr.KindUnauthorized:  http.StatusUnauthorized,
	apperr.KindNotFound:      http.StatusNotFound,
	apperr.KindConflict:      http.StatusConflict,
	apperr.KindUnprocessable: http.StatusUnprocessableEntity,
	apperr.KindUnavailable:   http.StatusServiceUnavailable,
}

// errorResponse maps any error to (status, code, message). Unknown errors
// become a generic 500 so internal details never reach the client.
func errorResponse(err error) (int, string, string) {
	var reqErr *requestError
	if errors.As(err, &reqErr) {
		return reqErr.status, reqErr.code, reqErr.message
	}
	var appErr *apperr.Error
	if errors.As(err, &appErr) {
		if status, ok := kindStatus[appErr.Kind]; ok {
			return status, appErr.Code, appErr.Message
		}
	}
	return http.StatusInternalServerError, "internal", "internal server error"
}

// writeErr writes err in the standard envelope and logs it (5xx at error
// level with the underlying cause, which the client never sees).
func (s *Server) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := errorResponse(err)
	switch {
	case status == http.StatusServiceUnavailable:
		// Expected under DB outages or client disconnects; WARN keeps
		// ERROR for things a human must look at.
		s.log.WarnContext(r.Context(), "request failed", "err", err, "code", code)
	case status >= 500:
		s.log.ErrorContext(r.Context(), "request failed", "err", err, "code", code)
	}
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ledgerd"`)
	}
	writeError(w, status, code, message)
}

// EncodeOutcome renders a money movement's outcome. It is passed to
// ledger.NewService and used both for the live response and for the copy
// stored under the idempotency key.
func EncodeOutcome(t ledger.Transfer, err error) (int, []byte) {
	if err != nil {
		status, code, message := errorResponse(err)
		return status, encodeJSON(errorBody{Error: errorDetail{Code: code, Message: message}})
	}
	return http.StatusCreated, encodeJSON(transferView(t))
}

// ---- JSON views ----
// Explicit view structs decouple the wire format from domain types and keep
// timestamps in UTC regardless of the server's time zone.

type userJSON struct {
	ID        uuid.UUID `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
}

type tokenJSON struct {
	Token     string    `json:"token"`
	TokenType string    `json:"token_type"`
	ExpiresAt time.Time `json:"expires_at"`
}

type accountJSON struct {
	ID        uuid.UUID `json:"id"`
	Balance   int64     `json:"balance"`
	Currency  string    `json:"currency"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func accountView(a ledger.Account) accountJSON {
	return accountJSON{ID: a.ID, Balance: a.Balance, Currency: a.Currency, Status: a.Status, CreatedAt: a.CreatedAt.UTC()}
}

type transferJSON struct {
	ID            uuid.UUID  `json:"id"`
	Kind          string     `json:"kind"`
	FromAccountID *uuid.UUID `json:"from_account_id,omitempty"` // omitted for deposits
	ToAccountID   uuid.UUID  `json:"to_account_id"`
	Amount        int64      `json:"amount"`
	Currency      string     `json:"currency"`
	CreatedAt     time.Time  `json:"created_at"`
}

func transferView(t ledger.Transfer) transferJSON {
	v := transferJSON{ID: t.ID, Kind: t.Kind, ToAccountID: t.ToAccountID, Amount: t.Amount, Currency: "INR", CreatedAt: t.CreatedAt.UTC()}
	if t.Kind != ledger.KindDeposit {
		from := t.FromAccountID
		v.FromAccountID = &from
	}
	return v
}

type entryJSON struct {
	ID           uuid.UUID `json:"id"`
	TransferID   uuid.UUID `json:"transfer_id"`
	Amount       int64     `json:"amount"`
	BalanceAfter int64     `json:"balance_after"`
	CreatedAt    time.Time `json:"created_at"`
}

type entriesPageJSON struct {
	Entries    []entryJSON `json:"entries"`
	NextCursor *string     `json:"next_cursor"`
}
