package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/suhaan-24/ledgerd/internal/outbox"
)

var _ outbox.Store = (*Store)(nil)

// ClaimDue leases due events in one statement.
//
// The inner SELECT ... FOR UPDATE SKIP LOCKED is what lets several replicas
// poll the same table safely: rows another replica is claiming right now are
// skipped instead of waited on, and rows it already claimed have
// next_attempt_at in the future so they no longer match. The outer UPDATE
// pushes next_attempt_at forward by the lease and counts the attempt.
func (s *Store) ClaimDue(ctx context.Context, limit int, lease time.Duration) ([]outbox.Event, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE outbox_events
		   SET attempts = attempts + 1,
		       next_attempt_at = now() + $2 * interval '1 microsecond'
		 WHERE id IN (
		       SELECT id FROM outbox_events
		        WHERE status = 'pending' AND next_attempt_at <= now()
		        ORDER BY next_attempt_at
		        LIMIT $1
		        FOR UPDATE SKIP LOCKED)
		RETURNING id, event_type, payload, attempts`,
		limit, lease.Microseconds())
	if err != nil {
		return nil, mapErr(err)
	}
	events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (outbox.Event, error) {
		var e outbox.Event
		err := r.Scan(&e.ID, &e.Type, &e.Payload, &e.Attempts)
		return e, err
	})
	return events, mapErr(err)
}

// MarkDelivered records a successful delivery. The attempts = $2 condition
// is a fencing token: if this worker's lease expired and another worker
// re-claimed the event (bumping attempts), this write does nothing.
func (s *Store) MarkDelivered(ctx context.Context, id uuid.UUID, attempt int) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		   SET status = 'delivered', delivered_at = now(), last_error = NULL
		 WHERE id = $1 AND attempts = $2 AND status = 'pending'`, id, attempt)
	return tag.RowsAffected() == 1, mapErr(err)
}

// MarkFailed records a failed attempt (fenced the same way as MarkDelivered).
func (s *Store) MarkFailed(ctx context.Context, id uuid.UUID, attempt int, errMsg string, retryIn time.Duration, dead bool) (bool, error) {
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		   SET last_error = $3,
		       next_attempt_at = now() + $4 * interval '1 microsecond',
		       status = CASE WHEN $5 THEN 'dead' ELSE 'pending' END
		 WHERE id = $1 AND attempts = $2 AND status = 'pending'`,
		id, attempt, errMsg, retryIn.Microseconds(), dead)
	return tag.RowsAffected() == 1, mapErr(err)
}
