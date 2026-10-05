package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// BalanceMismatch is an account whose stored balance disagrees with its
// ledger entries.
type BalanceMismatch struct {
	AccountID     uuid.UUID
	StoredBalance int64
	EntriesSum    int64
}

// ReconcileReport is the result of recomputing the ledger from scratch.
type ReconcileReport struct {
	Accounts  int
	Transfers int
	Entries   int
	// Sum of every balance including the system account. Double-entry means
	// money is only ever moved, never created, so this must be exactly 0.
	TotalBalance        int64
	BalanceMismatches   []BalanceMismatch // balance != SUM(entries)
	StaleBalanceAfter   []uuid.UUID       // newest entry's balance_after != balance
	UnbalancedTransfers []uuid.UUID       // not exactly 2 entries summing to 0
	NegativeUserBalance []uuid.UUID
}

// OK reports whether every invariant holds.
func (r ReconcileReport) OK() bool {
	return r.TotalBalance == 0 && len(r.BalanceMismatches) == 0 && len(r.StaleBalanceAfter) == 0 &&
		len(r.UnbalancedTransfers) == 0 && len(r.NegativeUserBalance) == 0
}

func (r ReconcileReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "accounts=%d transfers=%d entries=%d total_balance=%d", r.Accounts, r.Transfers, r.Entries, r.TotalBalance)
	fmt.Fprintf(&b, " balance_mismatches=%d stale_balance_after=%d unbalanced_transfers=%d negative_user_balances=%d",
		len(r.BalanceMismatches), len(r.StaleBalanceAfter), len(r.UnbalancedTransfers), len(r.NegativeUserBalance))
	for _, m := range r.BalanceMismatches {
		fmt.Fprintf(&b, "\n  MISMATCH account=%s stored=%d entries_sum=%d", m.AccountID, m.StoredBalance, m.EntriesSum)
	}
	for _, id := range r.UnbalancedTransfers {
		fmt.Fprintf(&b, "\n  UNBALANCED transfer=%s", id)
	}
	return b.String()
}

// Reconcile recomputes every balance from the ledger entries and checks the
// double-entry invariants. It runs in a REPEATABLE READ, read-only
// transaction so every query sees the same snapshot even while transfers
// keep committing (otherwise a transfer landing between two queries would
// look like a mismatch).
func (s *Store) Reconcile(ctx context.Context) (ReconcileReport, error) {
	var r ReconcileReport
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// This is a full scan by design. The pool's statement_timeout (5s)
		// protects request handlers; a batch job needs longer. SET LOCAL
		// only lasts until this transaction ends.
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '15min'`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM accounts), (SELECT count(*) FROM transfers),
			(SELECT count(*) FROM ledger_entries), (SELECT COALESCE(sum(balance), 0) FROM accounts)`,
		).Scan(&r.Accounts, &r.Transfers, &r.Entries, &r.TotalBalance); err != nil {
			return err
		}

		rows, err := tx.Query(ctx, `
			SELECT a.id, a.balance, COALESCE(sum(e.amount), 0)::bigint
			  FROM accounts a LEFT JOIN ledger_entries e ON e.account_id = a.id
			 GROUP BY a.id, a.balance
			HAVING a.balance <> COALESCE(sum(e.amount), 0)`)
		if err != nil {
			return err
		}
		if r.BalanceMismatches, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (BalanceMismatch, error) {
			var m BalanceMismatch
			return m, row.Scan(&m.AccountID, &m.StoredBalance, &m.EntriesSum)
		}); err != nil {
			return err
		}

		if r.StaleBalanceAfter, err = collectIDs(ctx, tx, `
			SELECT a.id FROM accounts a
			  JOIN LATERAL (SELECT balance_after FROM ledger_entries
			                 WHERE account_id = a.id ORDER BY created_at DESC, id DESC LIMIT 1) last ON true
			 WHERE last.balance_after <> a.balance`); err != nil {
			return err
		}
		if r.UnbalancedTransfers, err = collectIDs(ctx, tx, `
			SELECT t.id FROM transfers t LEFT JOIN ledger_entries e ON e.transfer_id = t.id
			 GROUP BY t.id
			HAVING count(e.id) <> 2 OR COALESCE(sum(e.amount), 0) <> 0`); err != nil {
			return err
		}
		r.NegativeUserBalance, err = collectIDs(ctx, tx,
			`SELECT id FROM accounts WHERE kind = 'user' AND balance < 0`)
		return err
	})
	return r, mapErr(err)
}

func collectIDs(ctx context.Context, tx pgx.Tx, sql string) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}
