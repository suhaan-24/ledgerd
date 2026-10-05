CREATE TABLE transfers (
    id              UUID        PRIMARY KEY,
    kind            TEXT        NOT NULL CHECK (kind IN ('deposit', 'transfer')),
    from_account_id UUID        NOT NULL REFERENCES accounts (id),
    to_account_id   UUID        NOT NULL REFERENCES accounts (id),
    amount          BIGINT      NOT NULL CHECK (amount > 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT transfers_distinct_accounts CHECK (from_account_id <> to_account_id)
);
CREATE INDEX transfers_from_account_idx ON transfers (from_account_id);
CREATE INDEX transfers_to_account_idx ON transfers (to_account_id);

CREATE TABLE ledger_entries (
    id            UUID        PRIMARY KEY,
    transfer_id   UUID        NOT NULL REFERENCES transfers (id),
    account_id    UUID        NOT NULL REFERENCES accounts (id),
    -- Negative = debit, positive = credit.
    amount        BIGINT      NOT NULL CHECK (amount <> 0),
    balance_after BIGINT      NOT NULL,
    -- clock_timestamp(), not now(): now() is the transaction START time, but
    -- entries are written after the account row lock is acquired. Using the
    -- time of the insert keeps created_at increasing per account in commit
    -- order, which cursor pagination relies on.
    created_at    TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT ledger_entries_one_per_account_per_transfer UNIQUE (transfer_id, account_id)
);
-- Serves "entries of account X, newest first, older than cursor".
CREATE INDEX ledger_entries_account_page_idx ON ledger_entries (account_id, created_at DESC, id DESC);

-- ---------------------------------------------------------------------------
-- Append-only: history is never edited. Corrections are new transfers.
-- ---------------------------------------------------------------------------
CREATE FUNCTION ledger_forbid_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: % is not allowed', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;

CREATE TRIGGER ledger_entries_append_only BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_forbid_mutation();
CREATE TRIGGER ledger_entries_no_truncate BEFORE TRUNCATE ON ledger_entries
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_forbid_mutation();
CREATE TRIGGER transfers_append_only BEFORE UPDATE OR DELETE ON transfers
    FOR EACH ROW EXECUTE FUNCTION ledger_forbid_mutation();
CREATE TRIGGER transfers_no_truncate BEFORE TRUNCATE ON transfers
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_forbid_mutation();

-- ---------------------------------------------------------------------------
-- Double-entry, enforced by the database at COMMIT time.
-- A deferred constraint trigger runs when the transaction commits, after all
-- inserts. Every transfer must have exactly two entries: -amount on the
-- source and +amount on the destination. Otherwise the commit fails.
-- ---------------------------------------------------------------------------
CREATE FUNCTION ledger_check_transfer_balanced() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    tid     UUID;
    total   INT;
    debits  INT;
    credits INT;
BEGIN
    IF TG_TABLE_NAME = 'transfers' THEN
        tid := NEW.id;
    ELSE
        tid := NEW.transfer_id;
    END IF;

    SELECT count(*),
           count(*) FILTER (WHERE e.account_id = t.from_account_id AND e.amount = -t.amount),
           count(*) FILTER (WHERE e.account_id = t.to_account_id   AND e.amount =  t.amount)
      INTO total, debits, credits
      FROM transfers t
      JOIN ledger_entries e ON e.transfer_id = t.id
     WHERE t.id = tid;

    IF total <> 2 OR debits <> 1 OR credits <> 1 THEN
        RAISE EXCEPTION 'transfer % is not balanced (entries=%, debits=%, credits=%)', tid, total, debits, credits
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER transfers_balanced
    AFTER INSERT ON transfers DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_transfer_balanced();
CREATE CONSTRAINT TRIGGER ledger_entries_balanced
    AFTER INSERT ON ledger_entries DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_transfer_balanced();

-- ---------------------------------------------------------------------------
-- Idempotency keys, scoped per user.
-- ---------------------------------------------------------------------------
CREATE TABLE idempotency_keys (
    user_id         UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    key             TEXT        NOT NULL CHECK (length(key) BETWEEN 1 AND 255),
    request_hash    BYTEA       NOT NULL CHECK (length(request_hash) = 32),
    -- Filled in the same transaction that claims the key, so a committed row
    -- always has a response.
    response_status INT,
    response_body   BYTEA,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at      TIMESTAMPTZ NOT NULL,
    -- The primary key IS the concurrency control: two requests with the same
    -- key cannot both insert; the second waits for the first to finish.
    PRIMARY KEY (user_id, key)
);
CREATE INDEX idempotency_keys_expires_at_idx ON idempotency_keys (expires_at);
