// Package outbox delivers the events that transfers write to the
// outbox_events table.
//
// Why an outbox: "commit the transfer, then send the notification" loses the
// notification if the process dies between the two steps, and "send, then
// commit" can notify about a transfer that then rolls back. Writing the event
// in the same transaction as the transfer makes the two atomic; this package
// then delivers committed events asynchronously, retrying until it succeeds.
//
// Delivery is AT-LEAST-ONCE. If a worker delivers an event and the process
// crashes before it records "delivered", the lease expires and the event is
// sent again. Consumers must deduplicate by event_id (part of every payload).
package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Event is a claimed outbox row.
type Event struct {
	ID       uuid.UUID
	Type     string
	Payload  []byte
	Attempts int // including the current one
}

// Store is the persistence the processor needs.
type Store interface {
	// ClaimDue leases up to limit due events (FOR UPDATE SKIP LOCKED), bumps
	// their attempt count and hides them from other claimers for lease.
	ClaimDue(ctx context.Context, limit int, lease time.Duration) ([]Event, error)
	// MarkDelivered and MarkFailed are fenced on the attempt number: they
	// only apply if the event is still pending with that attempt count,
	// i.e. this worker still owns the lease. They report whether they did.
	MarkDelivered(ctx context.Context, id uuid.UUID, attempt int) (bool, error)
	// MarkFailed records the error and either schedules a retry after
	// retryIn or, when dead is true, moves the event to the dead-letter state.
	MarkFailed(ctx context.Context, id uuid.UUID, attempt int, errMsg string, retryIn time.Duration, dead bool) (bool, error)
}

// Notifier delivers one event somewhere (a log, a webhook).
type Notifier interface {
	Notify(ctx context.Context, e Event) error
}

// Config tunes the processor.
type Config struct {
	Workers       int           // goroutines delivering in parallel
	BatchSize     int           // max events claimed per poll (never more than idle workers)
	PollInterval  time.Duration // sleep when nothing is due
	Lease         time.Duration // how long a claimed event is hidden from others
	NotifyTimeout time.Duration // max time for one delivery
	MarkTimeout   time.Duration // max time to record the outcome; 0 means 5s
	MaxAttempts   int           // then the event is dead-lettered
	BaseBackoff   time.Duration // first retry delay; doubles per attempt
	MaxBackoff    time.Duration
}

// Validate checks the config for values that would break the guarantees.
func (c Config) Validate() error {
	switch {
	case c.Workers < 1, c.BatchSize < 1, c.MaxAttempts < 1:
		return errors.New("outbox: Workers, BatchSize and MaxAttempts must be >= 1")
	case c.PollInterval <= 0, c.BaseBackoff <= 0, c.MaxBackoff < c.BaseBackoff:
		return errors.New("outbox: PollInterval and BaseBackoff must be > 0 and MaxBackoff >= BaseBackoff")
	case c.NotifyTimeout <= 0 || c.MarkTimeout <= 0 || c.Lease <= c.NotifyTimeout+c.MarkTimeout:
		// A claimed event is handed to an idle worker at once, so the
		// longest it can be held is one delivery plus recording the result.
		// The lease must outlast that, or another replica could claim and
		// deliver the same event concurrently.
		return errors.New("outbox: Lease must be longer than NotifyTimeout + MarkTimeout")
	}
	return nil
}

// Processor polls the outbox and fans events out to a worker pool.
type Processor struct {
	store    Store
	notifier Notifier
	cfg      Config
	log      *slog.Logger
}

// NewProcessor builds a Processor.
func NewProcessor(store Store, notifier Notifier, cfg Config, log *slog.Logger) (*Processor, error) {
	if cfg.MarkTimeout == 0 {
		cfg.MarkTimeout = 5 * time.Second
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Processor{store: store, notifier: notifier, cfg: cfg, log: log}, nil
}

// Run blocks until ctx is cancelled and every worker has finished.
//
// Shape: one dispatcher goroutine (this one) claims events and sends each on
// an unbuffered channel; N workers receive and deliver. The dispatcher only
// ever claims as many events as there are IDLE workers (tracked by the idle
// channel), so a claimed event goes straight to a worker. It never waits in
// a queue while its lease runs down. On shutdown the dispatcher stops
// claiming and closes the channel; each worker finishes the delivery it is
// in the middle of (bounded by NotifyTimeout + MarkTimeout) and exits.
// Nothing is ever claimed-but-unstarted, so nothing needs releasing.
func (p *Processor) Run(ctx context.Context) {
	jobs := make(chan Event)
	idle := make(chan struct{}, p.cfg.Workers)
	var wg sync.WaitGroup
	for range p.cfg.Workers {
		idle <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range jobs {
				p.deliver(e)
				idle <- struct{}{}
			}
		}()
	}

	p.dispatch(ctx, jobs, idle)
	close(jobs)
	wg.Wait()
	p.log.Info("outbox processor stopped")
}

func (p *Processor) dispatch(ctx context.Context, jobs chan<- Event, idle chan struct{}) {
	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()
	for {
		// Reserve at least one idle worker (waiting if all are busy), then
		// as many more as are free right now, up to BatchSize.
		select {
		case <-ctx.Done():
			return
		case <-idle:
		}
		reserved := 1
	more:
		for reserved < p.cfg.BatchSize {
			select {
			case <-idle:
				reserved++
			default:
				break more
			}
		}

		events, err := p.store.ClaimDue(ctx, reserved, p.cfg.Lease)
		if err != nil && ctx.Err() == nil {
			p.log.Error("outbox claim failed", "err", err)
		}
		for _, e := range events {
			jobs <- e // a reserved worker is waiting, so this does not block for long
		}
		for range reserved - len(events) {
			idle <- struct{}{} // hand back reservations we did not use
		}

		// Every reservation filled means more may already be due.
		if len(events) == reserved && ctx.Err() == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// deliver runs one delivery attempt and records the outcome.
//
// Two separate deadlines: one for the delivery, and a fresh one for
// recording the result. If they shared one, a delivery that timed out would
// leave no time to record the failure. The event would then never back off
// and never be dead-lettered. Neither uses the run context: an in-flight
// delivery should complete during shutdown rather than be cut off.
func (p *Processor) deliver(e Event) {
	nctx, cancel := context.WithTimeout(context.Background(), p.cfg.NotifyTimeout)
	err := p.notifier.Notify(nctx, e)
	cancel()

	mctx, cancel := context.WithTimeout(context.Background(), p.cfg.MarkTimeout)
	defer cancel()

	if err == nil {
		owned, markErr := p.store.MarkDelivered(mctx, e.ID, e.Attempts)
		switch {
		case markErr != nil:
			// The notification went out but we could not record it: the
			// lease will expire and it will be sent again (at-least-once).
			p.log.Error("outbox mark delivered failed", "event_id", e.ID, "err", markErr)
		case !owned:
			p.log.Warn("outbox lease lost before marking delivered", "event_id", e.ID, "attempt", e.Attempts)
		}
		return
	}

	dead := e.Attempts >= p.cfg.MaxAttempts
	retryIn := p.backoff(e.Attempts)
	owned, markErr := p.store.MarkFailed(mctx, e.ID, e.Attempts, err.Error(), retryIn, dead)
	switch {
	case markErr != nil:
		p.log.Error("outbox recording a failed delivery failed", "event_id", e.ID, "err", markErr)
	case !owned:
		p.log.Warn("outbox lease lost before recording failure", "event_id", e.ID, "attempt", e.Attempts)
	case dead:
		p.log.Error("outbox event dead-lettered", "event_id", e.ID, "attempts", e.Attempts, "err", err)
	default:
		p.log.Warn("outbox delivery failed, will retry", "event_id", e.ID, "attempt", e.Attempts, "retry_in", retryIn.String(), "err", err)
	}
}

// backoff returns BaseBackoff * 2^(attempt-1), capped at MaxBackoff, plus up
// to 50% jitter so failed events from one outage don't all retry together.
func (p *Processor) backoff(attempt int) time.Duration {
	d := p.cfg.BaseBackoff
	for i := 1; i < attempt && d < p.cfg.MaxBackoff; i++ {
		d *= 2
	}
	d = min(d, p.cfg.MaxBackoff)
	return d + rand.N(d/2+1) //nolint:gosec // jitter, not security
}

// ErrDeliveryFailed wraps a non-2xx webhook response.
var ErrDeliveryFailed = errors.New("delivery failed")

func statusError(code int) error {
	return fmt.Errorf("%w: webhook returned HTTP %d", ErrDeliveryFailed, code)
}
