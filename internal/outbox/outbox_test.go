package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/outbox"
	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/internal/testdb"
)

var quiet = slog.New(slog.NewJSONHandler(io.Discard, nil))

func fastConfig() outbox.Config {
	return outbox.Config{
		Workers: 4, BatchSize: 10, PollInterval: 10 * time.Millisecond,
		Lease: 2 * time.Second, NotifyTimeout: time.Second, MarkTimeout: 500 * time.Millisecond,
		MaxAttempts: 4, BaseBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
	}
}

func insertEvents(t *testing.T, db *testdb.DB, n int) []uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.Must(uuid.NewV7())
		payload, _ := json.Marshal(map[string]any{"event_id": ids[i], "type": "transfer.completed"})
		if _, err := db.Pool.Exec(context.Background(),
			`INSERT INTO outbox_events (id, event_type, aggregate_id, payload) VALUES ($1, 'transfer.completed', $2, $3)`,
			ids[i], uuid.New(), payload); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

type eventRow struct {
	status    string
	attempts  int
	lastError *string
	due       bool
}

func row(t *testing.T, db *testdb.DB, id uuid.UUID) eventRow {
	t.Helper()
	var r eventRow
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT status, attempts, last_error, next_attempt_at <= now() FROM outbox_events WHERE id = $1`, id).
		Scan(&r.status, &r.attempts, &r.lastError, &r.due); err != nil {
		t.Fatal(err)
	}
	return r
}

func waitFor(t *testing.T, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", limit)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func start(t *testing.T, p *outbox.Processor) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("processor did not stop within 10s")
		}
	}
}

type notifierFunc func(ctx context.Context, e outbox.Event) error

func (f notifierFunc) Notify(ctx context.Context, e outbox.Event) error { return f(ctx, e) }

func TestFailingDeliveryBacksOffThenDeadLetters(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	id := insertEvents(t, db, 1)[0]

	var mu sync.Mutex
	var calls []time.Time
	p, err := outbox.NewProcessor(store.New(db.Pool), notifierFunc(func(context.Context, outbox.Event) error {
		mu.Lock()
		calls = append(calls, time.Now())
		mu.Unlock()
		return errors.New("receiver is down")
	}), fastConfig(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	stop := start(t, p)
	waitFor(t, 10*time.Second, func() bool { return row(t, db, id).status == "dead" })
	time.Sleep(150 * time.Millisecond) // would any extra attempt sneak in?
	stop()

	r := row(t, db, id)
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 || r.attempts != 4 {
		t.Fatalf("delivery attempts = %d (row says %d), want exactly MaxAttempts=4, then stop", len(calls), r.attempts)
	}
	if r.lastError == nil || *r.lastError != "receiver is down" {
		t.Errorf("last_error = %v", r.lastError)
	}
	// Exponential: the gap before attempt n+1 is at least Base*2^(n-1).
	for i := 1; i < len(calls); i++ {
		minGap := fastConfig().BaseBackoff << (i - 1)
		if gap := calls[i].Sub(calls[i-1]); gap < minGap {
			t.Errorf("gap before attempt %d = %v, want >= %v", i+1, gap, minGap)
		}
	}
}

func TestTwoReplicasNeverDeliverTheSameEventConcurrently(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	ids := insertEvents(t, db, 200)

	var inFlight sync.Map // event ID -> struct{}
	var deliveries sync.Map
	var overlaps, total atomic.Int64
	notify := notifierFunc(func(_ context.Context, e outbox.Event) error {
		if _, busy := inFlight.LoadOrStore(e.ID, struct{}{}); busy {
			overlaps.Add(1)
		}
		time.Sleep(2 * time.Millisecond)
		inFlight.Delete(e.ID)
		n, _ := deliveries.LoadOrStore(e.ID, new(atomic.Int64))
		n.(*atomic.Int64).Add(1)
		total.Add(1)
		return nil
	})
	// Two processors, each with its own pool: like two pods.
	db2Pool, err := store.OpenPool(context.Background(), db.URL, store.PoolOptions{MaxConns: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer db2Pool.Close()
	p1, _ := outbox.NewProcessor(store.New(db.Pool), notify, fastConfig(), quiet)
	p2, _ := outbox.NewProcessor(store.New(db2Pool), notify, fastConfig(), quiet)
	stop1, stop2 := start(t, p1), start(t, p2)

	waitFor(t, 30*time.Second, func() bool {
		var pending int
		db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE status <> 'delivered'`).Scan(&pending) //nolint:errcheck
		return pending == 0
	})
	stop1()
	stop2()

	if overlaps.Load() != 0 {
		t.Fatalf("%d concurrent double deliveries", overlaps.Load())
	}
	for _, id := range ids {
		n, ok := deliveries.Load(id)
		if !ok || n.(*atomic.Int64).Load() != 1 {
			t.Fatalf("event %s delivered %v times, want 1", id, n)
		}
	}
	if total.Load() != 200 {
		t.Fatalf("total deliveries %d", total.Load())
	}
}

// TestCrashBeforeMarkRedelivers simulates a worker that delivered an event
// and then died before recording it: the lease expires and the event is
// delivered again. This is the at-least-once guarantee; the payload carries
// event_id so consumers can drop the duplicate.
func TestCrashBeforeMarkRedelivers(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	id := insertEvents(t, db, 1)[0]
	st := store.New(db.Pool)

	// "Crashed" worker: claims with a short lease, delivers, never marks.
	claimed, err := st.ClaimDue(context.Background(), 10, 300*time.Millisecond)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %d", err, len(claimed))
	}

	var got []outbox.Event
	var mu sync.Mutex
	p, _ := outbox.NewProcessor(st, notifierFunc(func(_ context.Context, e outbox.Event) error {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return nil
	}), fastConfig(), quiet)
	stop := start(t, p)

	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	early := len(got)
	mu.Unlock()
	if early != 0 {
		t.Fatal("event redelivered while its lease was still held")
	}
	waitFor(t, 5*time.Second, func() bool { return row(t, db, id).status == "delivered" })
	stop()

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].ID != id || got[0].Attempts != 2 {
		t.Fatalf("redelivery: %+v", got)
	}
	var payload struct {
		EventID uuid.UUID `json:"event_id"`
	}
	if err := json.Unmarshal(got[0].Payload, &payload); err != nil || payload.EventID != id {
		t.Fatalf("payload must carry event_id for dedupe: %s", got[0].Payload)
	}
}

// TestShutdownFinishesInFlightLeavesRestUntouched: with one worker, only
// one event is ever claimed at a time. On shutdown that delivery finishes
// and is recorded; the other events were never claimed, so another replica
// can take them immediately (pending, attempt count untouched, due now).
func TestShutdownFinishesInFlightLeavesRestUntouched(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	ids := insertEvents(t, db, 5)

	started := make(chan uuid.UUID, 5)
	release := make(chan struct{})
	cfg := fastConfig()
	cfg.Workers = 1
	p, _ := outbox.NewProcessor(store.New(db.Pool), notifierFunc(func(_ context.Context, e outbox.Event) error {
		started <- e.ID
		<-release
		return nil
	}), cfg, quiet)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	inFlight := <-started
	cancel() // SIGTERM while one delivery is in progress
	time.Sleep(100 * time.Millisecond)
	close(release) // the in-flight delivery completes
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}

	if r := row(t, db, inFlight); r.status != "delivered" {
		t.Fatalf("in-flight event status %q, want delivered", r.status)
	}
	for _, id := range ids {
		if id == inFlight {
			continue
		}
		r := row(t, db, id)
		if r.status != "pending" || r.attempts != 0 || !r.due {
			t.Errorf("event %s was claimed without an idle worker: %+v", id, r)
		}
	}
}

// TestTimedOutDeliveriesAreRecordedAndDeadLettered is the regression test
// for a bug found in review: the result used to be recorded with the
// delivery's own (already expired) deadline, so a webhook that timed out was
// never recorded, never backed off and never dead-lettered.
func TestTimedOutDeliveriesAreRecordedAndDeadLettered(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	id := insertEvents(t, db, 1)[0]

	cfg := fastConfig()
	cfg.MaxAttempts = 2
	cfg.NotifyTimeout = 50 * time.Millisecond
	var calls atomic.Int64
	p, _ := outbox.NewProcessor(store.New(db.Pool), notifierFunc(func(ctx context.Context, _ outbox.Event) error {
		calls.Add(1)
		<-ctx.Done() // a webhook that hangs until we give up
		return ctx.Err()
	}), cfg, quiet)
	stop := start(t, p)
	waitFor(t, 10*time.Second, func() bool { return row(t, db, id).status == "dead" })
	time.Sleep(200 * time.Millisecond)
	stop()

	r := row(t, db, id)
	if r.attempts != 2 || calls.Load() != 2 {
		t.Fatalf("attempts=%d calls=%d, want exactly 2 then dead", r.attempts, calls.Load())
	}
	if r.lastError == nil || !strings.Contains(*r.lastError, "deadline exceeded") {
		t.Fatalf("last_error = %v, want the timeout recorded", r.lastError)
	}
}

// TestLeaseNeverExpiresBeforeDeliveryStarts is the regression test for the
// second review finding: a config with BatchSize > Workers used to let
// events wait in the channel until their lease expired, so another replica
// could deliver them concurrently. Each delivery checks, against the
// database clock, that its lease is still valid when it starts.
func TestLeaseNeverExpiresBeforeDeliveryStarts(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	insertEvents(t, db, 16)

	cfg := fastConfig()
	cfg.Workers, cfg.BatchSize = 2, 8
	cfg.NotifyTimeout, cfg.MarkTimeout, cfg.Lease = 100*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond
	var expired, delivered atomic.Int64
	p, err := outbox.NewProcessor(store.New(db.Pool), notifierFunc(func(_ context.Context, e outbox.Event) error {
		var leaseHeld bool
		if err := db.Pool.QueryRow(context.Background(),
			`SELECT next_attempt_at > clock_timestamp() FROM outbox_events WHERE id = $1`, e.ID).Scan(&leaseHeld); err != nil {
			return err
		}
		if !leaseHeld {
			expired.Add(1)
		}
		time.Sleep(90 * time.Millisecond) // slow webhook
		delivered.Add(1)
		return nil
	}), cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	stop := start(t, p)
	waitFor(t, 20*time.Second, func() bool {
		var pending int
		db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE status <> 'delivered'`).Scan(&pending) //nolint:errcheck
		return pending == 0
	})
	stop()
	if expired.Load() != 0 {
		t.Fatalf("%d of %d deliveries started after their lease had expired", expired.Load(), delivered.Load())
	}
}

// TestMarksAreFencedByAttempt: a worker whose lease expired (and whose event
// was re-claimed by someone else) must not overwrite the new owner's result.
func TestMarksAreFencedByAttempt(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	id := insertEvents(t, db, 1)[0]
	st := store.New(db.Pool)
	ctx := context.Background()

	first, err := st.ClaimDue(ctx, 1, 50*time.Millisecond)
	if err != nil || len(first) != 1 || first[0].Attempts != 1 {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	time.Sleep(100 * time.Millisecond) // the first worker's lease expires
	second, err := st.ClaimDue(ctx, 1, time.Minute)
	if err != nil || len(second) != 1 || second[0].Attempts != 2 {
		t.Fatalf("second claim: %+v %v", second, err)
	}

	if ok, err := st.MarkFailed(ctx, id, 1, "stale worker", time.Hour, true); err != nil || ok {
		t.Fatalf("stale MarkFailed applied=%v err=%v, want ignored", ok, err)
	}
	if ok, err := st.MarkDelivered(ctx, id, 1); err != nil || ok {
		t.Fatalf("stale MarkDelivered applied=%v err=%v, want ignored", ok, err)
	}
	if r := row(t, db, id); r.status != "pending" || r.lastError != nil {
		t.Fatalf("stale worker changed the row: %+v", r)
	}
	if ok, err := st.MarkDelivered(ctx, id, 2); err != nil || !ok {
		t.Fatalf("owner MarkDelivered applied=%v err=%v", ok, err)
	}
}

func TestWebhookNotifier(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	var gotID, gotType, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID, gotType, gotCT = r.Header.Get("X-Event-ID"), r.Header.Get("X-Event-Type"), r.Header.Get("Content-Type")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	n := outbox.WebhookNotifier{URL: srv.URL, Client: srv.Client()}
	e := outbox.Event{ID: uuid.New(), Type: "transfer.completed", Payload: []byte(`{"a":1}`)}
	if err := n.Notify(context.Background(), e); !errors.Is(err, outbox.ErrDeliveryFailed) {
		t.Fatalf("502 must be a delivery failure, got %v", err)
	}
	if err := n.Notify(context.Background(), e); err != nil {
		t.Fatalf("204 must succeed: %v", err)
	}
	if gotID != e.ID.String() || gotType != e.Type || gotCT != "application/json" {
		t.Errorf("headers: id=%q type=%q ct=%q", gotID, gotType, gotCT)
	}
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	bad := fastConfig()
	bad.Lease = bad.NotifyTimeout + bad.MarkTimeout // delivery plus bookkeeping could outlive the lease
	if _, err := outbox.NewProcessor(nil, nil, bad, quiet); err == nil {
		t.Error("Lease <= NotifyTimeout + MarkTimeout must be rejected")
	}
	bad = fastConfig()
	bad.Workers = 0
	if _, err := outbox.NewProcessor(nil, nil, bad, quiet); err == nil {
		t.Error("Workers = 0 must be rejected")
	}
}
