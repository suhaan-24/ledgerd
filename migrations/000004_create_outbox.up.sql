-- Outbox pattern: the event row is inserted in the SAME transaction as the
-- transfer. Either both commit or neither does, so a committed transfer can
-- never lose its notification (and a rolled-back one never sends one).
CREATE TABLE outbox_events (
    id              UUID        PRIMARY KEY,
    event_type      TEXT        NOT NULL,
    aggregate_id    UUID        NOT NULL,
    payload         JSONB       NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'pending'
                                CHECK (status IN ('pending', 'delivered', 'dead')),
    attempts        INT         NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    -- When the event may next be picked up. While a worker holds it, this is
    -- pushed into the future (a lease), so other replicas skip it.
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at    TIMESTAMPTZ
);
-- Partial index: only undelivered events are ever polled, so the index stays
-- small no matter how many delivered events accumulate.
CREATE INDEX outbox_events_due_idx ON outbox_events (next_attempt_at) WHERE status = 'pending';
