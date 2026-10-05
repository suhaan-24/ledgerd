CREATE TABLE accounts (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    UUID        REFERENCES users (id) ON DELETE RESTRICT,
    -- 'system' is the single "outside world" account deposits come from.
    kind       TEXT        NOT NULL DEFAULT 'user' CHECK (kind IN ('user', 'system')),
    -- Paise. BIGINT, never NUMERIC-as-float or REAL.
    balance    BIGINT      NOT NULL DEFAULT 0,
    currency   CHAR(3)     NOT NULL DEFAULT 'INR' CHECK (currency = 'INR'),
    status     TEXT        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'frozen', 'closed')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- A user account has an owner; the system account has none.
    CONSTRAINT accounts_owner_matches_kind CHECK ((kind = 'user') = (user_id IS NOT NULL)),
    -- The database-level safety net behind the application's balance check:
    -- even a buggy code path cannot commit a negative user balance.
    CONSTRAINT accounts_balance_non_negative CHECK (kind = 'system' OR balance >= 0)
);

CREATE INDEX accounts_user_id_idx ON accounts (user_id, created_at);

-- Fixed ID, mirrored by ledger.SystemAccountID. It sorts lowest of all
-- UUIDs, so deposits always lock it first (consistent lock order).
INSERT INTO accounts (id, kind) VALUES ('00000000-0000-0000-0000-000000000001', 'system');
