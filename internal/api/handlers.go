package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/suhaan-24/ledgerd/internal/ledger"
)

// Handlers are thin: decode and validate the HTTP request, call one service
// method, encode the result. No business rules live here.

type credentialsRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (s *Server) handleSignup(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, s.authLimiter, "ip:"+s.clientIP(r)) {
		return
	}
	var req credentialsRequest
	if err := decodeJSON(r, &req, false); err != nil {
		s.writeErr(w, r, err)
		return
	}
	u, err := s.auth.Signup(r.Context(), req.Email, req.Password)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, userJSON{ID: u.ID, Email: u.Email, CreatedAt: u.CreatedAt.UTC()})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	// Two limits slow down password guessing: per client IP, and per target
	// email (so rotating IPs does not help against one account).
	if !s.allow(w, s.authLimiter, "ip:"+s.clientIP(r)) {
		return
	}
	var req credentialsRequest
	if err := decodeJSON(r, &req, false); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !s.allow(w, s.emailLimiter, "email:"+strings.ToLower(strings.TrimSpace(req.Email))) {
		return
	}
	tok, err := s.auth.Login(r.Context(), req.Email, req.Password)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, tokenJSON{Token: tok.Token, TokenType: "Bearer", ExpiresAt: tok.ExpiresAt.UTC()})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	// No fields today; an empty body or {} is accepted, anything else is not.
	var req struct{}
	if err := decodeJSON(r, &req, true); err != nil {
		s.writeErr(w, r, err)
		return
	}
	a, err := s.ledger.CreateAccount(r.Context(), userIDFrom(r.Context()))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, accountView(a))
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.ledger.ListAccounts(r.Context(), userIDFrom(r.Context()))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := struct {
		Accounts []accountJSON `json:"accounts"`
	}{Accounts: make([]accountJSON, 0, len(accounts))}
	for _, a := range accounts {
		out.Accounts = append(out.Accounts, accountView(a))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID("account id", r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	a, err := s.ledger.GetAccount(r.Context(), userIDFrom(r.Context()), id)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, accountView(a))
}

type depositRequest struct {
	Amount json.RawMessage `json:"amount"`
}

func (s *Server) handleDeposit(w http.ResponseWriter, r *http.Request) {
	key, err := idempotencyKey(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	id, err := parseUUID("account id", r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	var req depositRequest
	if err := decodeJSON(r, &req, false); err != nil {
		s.writeErr(w, r, err)
		return
	}
	amount, err := ledger.ParseAmount(req.Amount)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	res, err := s.ledger.Deposit(r.Context(), ledger.DepositInput{
		UserID: userIDFrom(r.Context()), AccountID: id, Amount: amount, IdempotencyKey: key,
	})
	s.writeResult(w, r, res, err)
}

type transferRequest struct {
	FromAccountID string          `json:"from_account_id"`
	ToAccountID   string          `json:"to_account_id"`
	Amount        json.RawMessage `json:"amount"`
}

func (s *Server) handleCreateTransfer(w http.ResponseWriter, r *http.Request) {
	key, err := idempotencyKey(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	var req transferRequest
	if err := decodeJSON(r, &req, false); err != nil {
		s.writeErr(w, r, err)
		return
	}
	from, err := parseUUID("from_account_id", req.FromAccountID)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	to, err := parseUUID("to_account_id", req.ToAccountID)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	amount, err := ledger.ParseAmount(req.Amount)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	res, err := s.ledger.Transfer(r.Context(), ledger.TransferInput{
		UserID: userIDFrom(r.Context()), FromAccountID: from, ToAccountID: to, Amount: amount, IdempotencyKey: key,
	})
	s.writeResult(w, r, res, err)
}

// writeResult writes an idempotent operation's stored status and body.
func (s *Server) writeResult(w http.ResponseWriter, r *http.Request, res ledger.Result, err error) {
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if res.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeRaw(w, res.Status, res.Body)
}

func idempotencyKey(r *http.Request) (string, error) {
	key := r.Header.Get("Idempotency-Key")
	return key, ledger.ValidateIdempotencyKey(key)
}

func (s *Server) handleGetTransfer(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID("transfer id", r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	t, err := s.ledger.GetTransfer(r.Context(), userIDFrom(r.Context()), id)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, transferView(t))
}

func (s *Server) handleListEntries(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID("account id", r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	limit, err := ledger.ParseLimit(q.Get("limit"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	page, err := s.ledger.ListEntries(r.Context(), userIDFrom(r.Context()), id, limit, q.Get("cursor"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := entriesPageJSON{Entries: make([]entryJSON, 0, len(page.Entries))}
	for _, e := range page.Entries {
		out.Entries = append(out.Entries, entryJSON{
			ID: e.ID, TransferID: e.TransferID, Amount: e.Amount, BalanceAfter: e.BalanceAfter, CreatedAt: e.CreatedAt.UTC(),
		})
	}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	writeJSON(w, http.StatusOK, out)
}
