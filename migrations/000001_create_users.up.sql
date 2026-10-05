CREATE TABLE users (
    -- UUIDs, not sequential integers: IDs appear in URLs, and sequential IDs
    -- let anyone count our users or guess other users' IDs.
    -- gen_random_uuid() is built into Postgres 13+ (no extension needed).
    id            UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Stored lower-cased by the application; the CHECK makes that a guarantee
    -- so the UNIQUE constraint is effectively case-insensitive.
    email         TEXT        NOT NULL UNIQUE CHECK (email = lower(email)),
    password_hash TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
