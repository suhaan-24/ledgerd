package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/suhaan-24/ledgerd/internal/ledger"
)

// Compile-time proof that Store and txStore satisfy the ledger interfaces.
var (
	_ ledger.Store = (*Store)(nil)
	_ ledger.Tx    = (*txStore)(nil)
)

const accountColumns = `id, user_id, balance, currency, status, created_at`

func scanAccount(row pgx.Row) (ledger.Account, error) {
	var a ledger.Account
	err := row.Scan(&a.ID, &a.UserID, &a.Balance, &a.Currency, &a.Status, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.Account{}, ledger.ErrNotFound
	}
	return a, mapErr(err)
}

// WithTx runs fn in a READ COMMITTED transaction.
//
// READ COMMITTED (Postgres's default) is enough here because correctness
// comes from explicit row locks (SELECT ... FOR UPDATE) on the accounts being
// changed, not from the isolation level. pgx.BeginTxFunc commits when fn
// returns nil and rolls back on error or panic. If ctx is cancelled (client
// disconnected), the in-flight query is aborted and the transaction rolls
// back: nothing is ever committed half-way.
func (s *Store) WithTx(ctx context.Context, fn func(ledger.Tx) error) error {
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		return fn(&txStore{tx: tx})
	})
	return mapErr(err)
}

// CreateAccount enforces the per-user account cap atomically: it locks the
// user's row, counts, then inserts, so two concurrent requests cannot both
// see "4 of 5" and create a 6th.
func (s *Store) CreateAccount(ctx context.Context, userID uuid.UUID, maxAccounts int) (ledger.Account, error) {
	var a ledger.Account
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if maxAccounts > 0 {
			var n int
			// Same lock as txStore.LockUser (see there for why NO KEY UPDATE).
			if err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID).Scan(&n); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM accounts WHERE user_id = $1`, userID).Scan(&n); err != nil {
				return err
			}
			if n >= maxAccounts {
				return ledger.ErrAccountLimitReached
			}
		}
		var err error
		a, err = scanAccount(tx.QueryRow(ctx, `INSERT INTO accounts (user_id) VALUES ($1) RETURNING `+accountColumns, userID))
		return err
	})
	return a, mapErr(err)
}

func (s *Store) GetAccount(ctx context.Context, id uuid.UUID) (ledger.Account, error) {
	return scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id = $1`, id))
}

func (s *Store) ListAccounts(ctx context.Context, userID uuid.UUID) ([]ledger.Account, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE user_id = $1 ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, mapErr(err)
	}
	accounts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ledger.Account, error) {
		return scanAccount(r)
	})
	return accounts, mapErr(err)
}

func (s *Store) GetTransfer(ctx context.Context, id uuid.UUID) (ledger.Transfer, error) {
	var t ledger.Transfer
	err := s.pool.QueryRow(ctx,
		`SELECT id, kind, from_account_id, to_account_id, amount, created_at FROM transfers WHERE id = $1`, id,
	).Scan(&t.ID, &t.Kind, &t.FromAccountID, &t.ToAccountID, &t.Amount, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.Transfer{}, ledger.ErrNotFound
	}
	return t, mapErr(err)
}

// ListEntries uses keyset ("seek") pagination: the row comparison
// (created_at, id) < ($2, $3) jumps straight to the cursor position via the
// (account_id, created_at DESC, id DESC) index. id breaks ties between
// entries with the same timestamp, so the order is total and stable.
func (s *Store) ListEntries(ctx context.Context, accountID uuid.UUID, after *ledger.EntryCursor, limit int) ([]ledger.Entry, error) {
	var (
		rows pgx.Rows
		err  error
	)
	const cols = `id, transfer_id, account_id, amount, balance_after, created_at`
	if after == nil {
		rows, err = s.pool.Query(ctx,
			`SELECT `+cols+` FROM ledger_entries WHERE account_id = $1
			 ORDER BY created_at DESC, id DESC LIMIT $2`, accountID, limit)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT `+cols+` FROM ledger_entries WHERE account_id = $1 AND (created_at, id) < ($2, $3)
			 ORDER BY created_at DESC, id DESC LIMIT $4`, accountID, after.CreatedAt, after.ID, limit)
	}
	if err != nil {
		return nil, mapErr(err)
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ledger.Entry, error) {
		var e ledger.Entry
		err := r.Scan(&e.ID, &e.TransferID, &e.AccountID, &e.Amount, &e.BalanceAfter, &e.CreatedAt)
		return e, err
	})
	return entries, mapErr(err)
}

// txStore implements ledger.Tx on top of one pgx transaction.
type txStore struct {
	tx pgx.Tx
}

// ClaimIdempotencyKey inserts (user, key). On conflict with an EXPIRED row
// it takes the row over (ON CONFLICT ... DO UPDATE ... WHERE expired). On
// conflict with a live row nothing is returned, and we read that row back.
//
// If another transaction has inserted the same key but not committed yet,
// this INSERT waits on the unique index until it commits or rolls back.
// That wait is what makes concurrent same-key requests produce one transfer.
func (t *txStore) ClaimIdempotencyKey(ctx context.Context, c ledger.IdempotencyClaim) (*ledger.StoredResponse, error) {
	var claimed bool
	err := t.tx.QueryRow(ctx, `
		INSERT INTO idempotency_keys (user_id, key, request_hash, expires_at)
		VALUES ($1, $2, $3, now() + $4 * interval '1 microsecond')
		ON CONFLICT (user_id, key) DO UPDATE
		   SET request_hash = EXCLUDED.request_hash,
		       response_status = NULL,
		       response_body = NULL,
		       created_at = now(),
		       expires_at = EXCLUDED.expires_at
		 WHERE idempotency_keys.expires_at <= now()
		RETURNING true`,
		c.UserID, c.Key, c.RequestHash, c.TTL.Microseconds(),
	).Scan(&claimed)
	if err == nil {
		return nil, nil // the key is ours
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, mapErr(err)
	}

	var (
		stored ledger.StoredResponse
		status *int
	)
	err = t.tx.QueryRow(ctx,
		`SELECT request_hash, response_status, response_body FROM idempotency_keys WHERE user_id = $1 AND key = $2`,
		c.UserID, c.Key,
	).Scan(&stored.RequestHash, &status, &stored.Body)
	if err != nil {
		return nil, mapErr(err)
	}
	if status != nil {
		stored.Status = *status
	}
	return &stored, nil
}

func (t *txStore) SaveIdempotencyResponse(ctx context.Context, userID uuid.UUID, key string, status int, body []byte) error {
	_, err := t.tx.Exec(ctx,
		`UPDATE idempotency_keys SET response_status = $3, response_body = $4 WHERE user_id = $1 AND key = $2`,
		userID, key, status, body)
	return mapErr(err)
}

// LockUser serialises one user's deposits (and account creation).
//
// FOR NO KEY UPDATE, not FOR UPDATE: earlier in the same transaction the
// idempotency-key INSERT has a foreign key to users, which takes a FOR KEY
// SHARE lock on this row. FOR UPDATE conflicts with KEY SHARE, so two
// concurrent deposits would each hold KEY SHARE and wait for the other's:
// a deadlock (found by TestDemoAbuseLimits). NO KEY UPDATE does not
// conflict with KEY SHARE but does conflict with itself, which is exactly
// the serialisation we want.
func (t *txStore) LockUser(ctx context.Context, userID uuid.UUID) error {
	var one int
	err := t.tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID).Scan(&one)
	return mapErr(err)
}

func (t *txStore) DepositedSince(ctx context.Context, userID uuid.UUID, window time.Duration) (int64, error) {
	var sum int64
	err := t.tx.QueryRow(ctx, `
		SELECT COALESCE(sum(t.amount), 0)::bigint
		  FROM transfers t JOIN accounts a ON a.id = t.to_account_id
		 WHERE t.kind = 'deposit' AND a.user_id = $1
		   AND t.created_at > now() - $2 * interval '1 microsecond'`,
		userID, window.Microseconds()).Scan(&sum)
	return sum, mapErr(err)
}

// LockAccount reads the account and locks its row until the transaction
// ends. Any other transaction trying to lock or update the same row waits.
func (t *txStore) LockAccount(ctx context.Context, id uuid.UUID) (ledger.Account, error) {
	return scanAccount(t.tx.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id = $1 FOR UPDATE`, id))
}

func (t *txStore) SetBalance(ctx context.Context, id uuid.UUID, balance int64) error {
	_, err := t.tx.Exec(ctx, `UPDATE accounts SET balance = $2, updated_at = now() WHERE id = $1`, id, balance)
	return mapErr(err)
}

func (t *txStore) InsertTransfer(ctx context.Context, tr ledger.Transfer) (ledger.Transfer, error) {
	err := t.tx.QueryRow(ctx,
		`INSERT INTO transfers (id, kind, from_account_id, to_account_id, amount)
		 VALUES ($1, $2, $3, $4, $5) RETURNING created_at`,
		tr.ID, tr.Kind, tr.FromAccountID, tr.ToAccountID, tr.Amount,
	).Scan(&tr.CreatedAt)
	return tr, mapErr(err)
}

func (t *txStore) InsertEntry(ctx context.Context, e ledger.Entry) (ledger.Entry, error) {
	err := t.tx.QueryRow(ctx,
		`INSERT INTO ledger_entries (id, transfer_id, account_id, amount, balance_after)
		 VALUES ($1, $2, $3, $4, $5) RETURNING created_at`,
		e.ID, e.TransferID, e.AccountID, e.Amount, e.BalanceAfter,
	).Scan(&e.CreatedAt)
	return e, mapErr(err)
}

func (t *txStore) InsertOutboxEvent(ctx context.Context, e ledger.OutboxEvent) error {
	_, err := t.tx.Exec(ctx,
		`INSERT INTO outbox_events (id, event_type, aggregate_id, payload) VALUES ($1, $2, $3, $4)`,
		e.ID, e.Type, e.AggregateID, e.Payload)
	return mapErr(err)
}

// DeleteExpiredIdempotencyKeys removes up to batch expired keys and reports
// how many were deleted. Small batches keep each DELETE's locks short.
func (s *Store) DeleteExpiredIdempotencyKeys(ctx context.Context, batch int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM idempotency_keys
		 WHERE (user_id, key) IN (
		       SELECT user_id, key FROM idempotency_keys
		        WHERE expires_at <= now()
		        LIMIT $1)`, batch)
	return tag.RowsAffected(), mapErr(err)
}

// RunIdempotencyJanitor deletes expired keys every interval until ctx ends.
func (s *Store) RunIdempotencyJanitor(ctx context.Context, interval time.Duration, onErr func(error)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for {
			n, err := s.DeleteExpiredIdempotencyKeys(ctx, 1000)
			if err != nil {
				if ctx.Err() == nil {
					onErr(err)
				}
				break
			}
			if n < 1000 {
				break
			}
		}
	}
}
