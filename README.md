# ledgerd

**Live API docs (Swagger UI): <https://ledgerd.onrender.com/docs>** ·
web app: <https://ledgerd.onrender.com/> ·
locally: <http://localhost:8080/docs>

> Hosted on Render's free tier: the service sleeps after 15 minutes without
> traffic, so the first request after that can take up to a minute.

ledgerd is a payments ledger API in Go. It does the part of a wallet
product that must never be wrong: moving money between accounts. Every movement
is a double-entry transaction (two entries summing to zero) committed in one
Postgres transaction with both account rows locked in a fixed order. Retries
are made safe with idempotency keys, and notifications go through a
transactional outbox so none are lost. Postgres itself enforces the rules as a
second line of defence: balances cannot go negative, unbalanced transfers
cannot commit, and history is append-only. The behaviour is pinned down by
92 tests run with the race detector against real Postgres. Those include a
100-goroutine concurrency test, fuzzing, a property-based test and
fault-injection tests, and every edge case is listed in
[docs/EDGE_CASES.md](docs/EDGE_CASES.md).

Standard library `net/http` (Go 1.22 routing), `pgx/v5` with raw SQL,
`log/slog`, `golang-jwt/jwt/v5`, `x/time/rate`, bcrypt. No web framework, no ORM.

## Architecture

```mermaid
flowchart LR
    client[Client / Swagger UI / demo page] -->|HTTPS + JWT| mw

    subgraph ledgerd [ledgerd process]
        mw[Middleware<br/>request ID · access log · panic recovery<br/>body limit · timeout · JWT · rate limit] --> h[Handlers<br/>internal/api]
        h --> auth[auth.Service<br/>bcrypt · JWT]
        h --> svc[ledger.Service<br/>limits · lock order · idempotency · retries]
        auth --> store[store<br/>raw SQL, pgxpool]
        svc --> store
        disp[Outbox dispatcher] -->|channel| w1[worker 1]
        disp --> w2[worker 2]
        disp --> wn[worker N]
        jan[Idempotency-key janitor]
    end

    store -->|one transaction:<br/>lock accounts, 2 entries,<br/>outbox row, idempotency response| pg[(PostgreSQL)]
    disp -->|claim due events<br/>FOR UPDATE SKIP LOCKED| pg
    w1 & w2 & wn -->|mark delivered / retry / dead| pg
    w1 & w2 & wn -->|POST event| hook[WEBHOOK_URL or log]
    jan -->|delete expired keys| pg
```

```
cmd/ledgerd/       main: config, wiring, graceful shutdown, -migrate / -reconcile / -healthcheck
internal/config    environment variables → Config (all errors reported at once)
internal/api       routing, middleware, strict JSON decoding, error envelope (thin handlers)
internal/auth      signup, login, JWT
internal/ledger    business rules: money, transfers, idempotency, cursors, retries
internal/store     every SQL statement; migrations runner; reconciliation
internal/outbox    worker pool that delivers outbox events
internal/apperr    domain error type (Kind + stable code) that api maps to HTTP statuses
migrations/        versioned SQL, embedded into the binary
api/               openapi.yaml + vendored Swagger UI (embedded)
web/               optional demo page (static HTML + vanilla JS)
deploy/k8s/        Kubernetes manifests (verified on kind)
loadtest/          k6 script and measured results
```

## Design decisions

**Money is `int64` paise, never a float.** `0.1 + 0.2 != 0.3` in binary
floating point, so float balances drift and two systems stop agreeing.
Integers are exact. The API takes and returns integers only. `"100"`, `100.5`
and `1e2` are each rejected with their own error code, and the arithmetic is
overflow-checked, so a balance near `int64` max is rejected instead of
wrapping to a negative number. Even the demo page parses rupee input with
string and `BigInt` maths.

**Double-entry, including deposits.** A transfer writes two
`ledger_entries` rows: `-amount` on the source and `+amount` on the
destination. A deposit is a transfer *from a seeded system account*, which is
the only account allowed below zero. So the sum of all balances is
always exactly 0, which gives reconciliation a hard invariant to check.
Postgres enforces it too: a deferred constraint trigger rejects, at `COMMIT`,
any transfer that does not have exactly one matching debit and one matching
credit.

**`SELECT … FOR UPDATE` in ascending account-ID order.** Each transfer locks
both account rows before reading balances, so two concurrent transfers cannot
both spend the same money. Locking in a global order (smaller UUID first)
means A→B and B→A both try to lock `min(A, B)` first: one waits for the
other instead of each holding one lock and waiting forever.
`TestOppositeTransfersDoNotDeadlock` runs that pattern with retries disabled
and gets zero failures. There is still a bounded, jittered retry on
deadlock or serialization errors as a safety net, ending in 503 `contention`,
never 500. Isolation stays at READ COMMITTED because correctness comes from
the explicit row locks. Balances are also protected by
`CHECK (balance >= 0)`.

**Idempotency keys are claimed inside the transfer's own transaction.**
`POST /v1/transfers` and deposits require `Idempotency-Key`. The key is
inserted (primary key `(user_id, key)`) in the same transaction that moves the
money, together with a SHA-256 of the canonical request and the exact
response bytes. Consequences:

- *Same key, same request* → the stored status and body, byte for byte, plus
  `Idempotent-Replayed: true`.
- *Same key, different request* → 422 `idempotency_key_reused`.
- *Concurrent requests with one key*: the second `INSERT` blocks on the
  unique index until the first commits, then reads its response. Exactly
  one transfer happens.
- *Crash mid-request*: the key rolls back with the transfer, so there is no
  "stuck in progress" key and the client's retry simply runs.
- *What is stored*: business outcomes (`insufficient_funds`, frozen, limits)
  are stored, so one key means one outcome even after a top-up. Validation
  errors and 404s are not, so the client can fix the request and reuse the key.
- Keys expire after `IDEMPOTENCY_TTL` (24h); a janitor deletes them.

**Transactional outbox.** Sending a notification after commit loses it if
the process dies in between; sending before commit can announce a transfer
that then rolls back. Instead the event row is inserted in the same
transaction as the transfer. A dispatcher goroutine claims due events with
`FOR UPDATE SKIP LOCKED` (so every replica can poll safely) and a lease, then
hands them to N worker goroutines over a channel. It only claims as many
events as there are idle workers, so a claimed event never waits in a queue
while its lease runs out. The lease must exceed the delivery timeout plus the
time to record the result, and that result is written with a fresh deadline,
fenced on the attempt number. So a timed-out webhook is still recorded, and
a worker that lost its lease cannot overwrite the new owner's result.
Failures retry with exponential backoff and jitter and are dead-lettered
after `OUTBOX_MAX_ATTEMPTS`. Delivery is **at-least-once**: a crash between
"delivered" and "marked delivered" means a redelivery after the lease
expires, so the payload carries `event_id` for consumers to deduplicate.

**Cursor pagination, not OFFSET.** `OFFSET 10000` makes Postgres read and
discard 10,000 rows, and an insert between two page requests shifts every row,
producing duplicates. A keyset cursor `(created_at, id) < (…)` seeks through
the `(account_id, created_at DESC, id DESC)` index, so every page costs the
same and new entries cannot disturb older pages. Entry timestamps use
`clock_timestamp()`, taken after the account row lock, so they increase in
commit order per account. Cursors are opaque and HMAC-signed, so they
can't be forged or used on another account.

Also deliberate: other users' resources return **404, not 403** (a 403 would
confirm the ID exists), and ownership is checked with a plain read *before*
any row lock, so a stranger who knows your account ID cannot hold your
account's lock; liveness never touches the database (a DB outage
must not restart every pod) while readiness does; the JWT parser accepts
HS256 only (`alg: none` rejected); and login runs bcrypt even for unknown
emails so timing does not reveal who has an account.

## Run locally

```sh
docker compose up --build          # API on :8080, Postgres on host port 5433
open http://localhost:8080/docs    # Swagger UI
open http://localhost:8080/        # web app
```

Without Docker for the app: `make run` (starts only Postgres in Docker).
All configuration is environment variables. The main ones:

| Variable | Default | Meaning |
|---|---|---|
| `DATABASE_URL` | *(required)* | Postgres URL |
| `JWT_SECRET` | *(required, ≥ 32 bytes)* | HMAC key for JWTs (cursor key is derived from it) |
| `PORT` / `HTTP_ADDR` | `:8080` | Listen address (`PORT` is what Render sets) |
| `MAX_TRANSFER_PAISE` / `MAX_BALANCE_PAISE` | ₹1,00,000 / ₹1,00,00,000 | Business limits |
| `IDEMPOTENCY_TTL` | `24h` | How long a key's response is replayed |
| `RATE_LIMIT_RPS` / `RATE_LIMIT_BURST` | `10` / `20` | Token bucket per authenticated user |
| `AUTH_RATE_LIMIT_RPS` / `AUTH_RATE_LIMIT_BURST` | `1` / `10` | Per IP for signup/login (plus a fixed 10 login attempts per email per 15 min) |
| `MAX_ACCOUNTS_PER_USER` / `DAILY_DEPOSIT_LIMIT_PAISE` / `DEPOSITS_ENABLED` | `5` / ₹10,00,000 / `true` | Public-demo safeguards (`0` = unlimited) |
| `REQUEST_TIMEOUT` / `DB_STATEMENT_TIMEOUT` | `10s` / `5s` | Request deadline / server-side query limit |
| `SHUTDOWN_DELAY` / `SHUTDOWN_TIMEOUT` | `0s` / `15s` | Fail readiness first, then drain |
| `OUTBOX_WORKERS` / `OUTBOX_MAX_ATTEMPTS` / `WEBHOOK_URL` | `4` / `8` / *(log only)* | Outbox delivery |
| `BCRYPT_COST`, `JWT_TTL`, `DB_MAX_CONNS`, `DB_CONNECT_ATTEMPTS`, `MIGRATE_ON_START`, `TRUST_PROXY`, `LOG_LEVEL`, `MAX_BODY_BYTES` | see `internal/config` | |

## API by example

Amounts are paise. Errors always look like `{"error":{"code":"…","message":"…"}}`.

```sh
B=http://localhost:8080

# health
curl $B/healthz                                   # {"status":"ok"}   (liveness, no DB)
curl $B/readyz                                    # {"status":"ready"} (pings the DB)

# sign up, log in
curl -X POST $B/v1/auth/signup -H 'Content-Type: application/json' \
  -d '{"email":"asha@example.com","password":"correct-horse-42"}'
TOKEN=$(curl -s -X POST $B/v1/auth/login -H 'Content-Type: application/json' \
  -d '{"email":"asha@example.com","password":"correct-horse-42"}' | jq -r .token)
AUTH="Authorization: Bearer $TOKEN"

# wallets
A=$(curl -s -X POST $B/v1/accounts -H "$AUTH" | jq -r .id)
C=$(curl -s -X POST $B/v1/accounts -H "$AUTH" | jq -r .id)
curl $B/v1/accounts -H "$AUTH"                    # list mine
curl $B/v1/accounts/$A -H "$AUTH"                 # one (404 if not mine)

# deposit ₹500 (idempotent)
curl -X POST $B/v1/accounts/$A/deposit -H "$AUTH" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(uuidgen)" -d '{"amount":50000}'

# transfer ₹123.45; run it twice with the same key: same response, money moves once
KEY=$(uuidgen)
curl -i -X POST $B/v1/transfers -H "$AUTH" -H 'Content-Type: application/json' -H "Idempotency-Key: $KEY" \
  -d "{\"from_account_id\":\"$A\",\"to_account_id\":\"$C\",\"amount\":12345}"
curl -i -X POST $B/v1/transfers -H "$AUTH" -H 'Content-Type: application/json' -H "Idempotency-Key: $KEY" \
  -d "{\"from_account_id\":\"$A\",\"to_account_id\":\"$C\",\"amount\":12345}"   # Idempotent-Replayed: true

curl $B/v1/transfers/<transfer-id> -H "$AUTH"

# ledger entries, newest first, cursor pagination
curl "$B/v1/accounts/$A/entries?limit=2" -H "$AUTH"                  # → next_cursor
curl "$B/v1/accounts/$A/entries?limit=2&cursor=<next_cursor>" -H "$AUTH"
```

## Test

```sh
make test        # go test -race ./... (starts Postgres 16 via testcontainers; needs Docker)
make test-db     # same, against the docker-compose Postgres
make cover       # coverage merged across packages
make fuzz        # 30 s per fuzz target
make lint        # go vet + golangci-lint
make lint-spec   # Redocly lint of api/openapi.yaml
make reconcile   # recompute every balance from entries; exit 1 on mismatch
```

Every integration test creates its own database on the server, so tests run
in parallel and never see each other's rows. CI (GitHub Actions) runs
vet, golangci-lint, govulncheck, a route ↔ OpenAPI drift check, Redocly,
`go test -race` against a Postgres service container, the unit tests 20
times in a row (to catch flaky tests), a fuzz smoke test, and a Docker build.
It uses the latest Go 1.26 patch release, not the `go.mod` minimum.

**Coverage** (`make cover`, merged across all test packages; it varies by a
few tenths between runs, so call it ~90%): last run **90.2%** overall:
ledger **91.1%**, store **85.0%**, api 92.1%, auth 94.4%, outbox 89.8%,
config 100%.

## Load test

`k6 run loadtest/transfer.js`: 50 virtual users for 60 s, each moving 1-100
paise between two wallets, new idempotency key per request. Measured on
2026-11-30 against `docker compose` with rate limits raised:

| Metric | Value |
|---|---|
| Transfers completed | 130,340 in the 60 s load phase ≈ **2,172 transfers/s** (k6 reports 1,719/s because it divides by 75.8 s including setup) |
| Latency p50 / p95 / p99 | **21.86 ms / 29.48 ms / 40.6 ms** (max 144.64 ms) |
| Error rate | **0.00%** (0 of 130,340) |
| Ledger after the run | reconcile: 137,617 transfers, total balance 0, 0 mismatches |
| Machine | Apple M4 (10 cores), 16 GB, macOS 27.2.1; Docker Desktop VM 10 CPUs / 7.7 GiB; k6 v2.4.0 on the same laptop |

Load generator, API and database shared one laptop, so treat this as a
lower bound on a dev machine and not a capacity plan. The workload is also
easy on purpose: 20 users each moving money between their own two wallets,
so there is little lock contention, no deposits and no hot account. An
independent re-run on the same machine measured 2,487/s at p95 25 ms. Raw output:
[loadtest/RESULTS.md](loadtest/RESULTS.md).

## Deploy

- **Kubernetes:** [deploy/k8s/README.md](deploy/k8s/README.md): 2 replicas,
  probes, limits, non-root read-only container. Verified on kind,
  including 260/260 transfers succeeding during a rolling restart.
- **Render + Neon (free):** [docs/DEPLOY.md](docs/DEPLOY.md), step by step.
  Migrations run on startup. **The free Render service sleeps after 15
  minutes idle, so the first request after that can take up to a minute;**
  Neon's free database also suspends when idle.

## Known limitations and what I'd do next

What this does not handle compared with a real payment system:

- **No real money rails.** Deposits are simulated; there is no bank / UPI /
  card integration, settlement, refunds, chargebacks or payouts, and no
  handling of a third party that times out without saying whether it charged.
- **No KYC, AML or fraud controls**: no identity verification, sanctions
  screening or transaction monitoring. The only velocity limits are the demo
  safeguards (5 wallets per user, a daily cap on simulated deposits).
- **Single currency (INR), no FX**, no fees, no taxes, no interest.
- **Audit and compliance**: entries are append-only, but there is no
  separate tamper-evident audit log (e.g. hash-chained or WORM storage), no
  admin actions with maker-checker approval, no data retention policy, and no
  PCI / RBI-specific controls. Frozen/closed status is set only via SQL.
- **Scale ceiling**: one Postgres primary. Every deposit locks the single
  system account row, so deposits serialise. A real system would shard
  that account or not keep a running balance on it. Very hot user
  accounts serialise too. There's no sharding, read replicas or multi-region
  setup.
- **Rate limits are per process**: with N replicas a user effectively gets
  N× the limit. That needs a shared store such as Redis. The per-email
  login limit also lets an attacker lock a victim out of logging in for up
  to 15 minutes; a real system would add CAPTCHA or step-up checks rather
  than a hard lock.
- **Auth is minimal**: no refresh tokens, logout or token revocation, no
  MFA, no email verification. Signup reveals whether an email is
  registered (409).
- **Idempotency keys expire after 24h**: a retry with the same key after
  that runs as a new request and can move money again. Clients must not
  retry a payment with an old key after a day.
- **Outbox**: delivered rows are never pruned, dead letters need a manual
  `UPDATE` to requeue, polling adds up to 500 ms latency
  (`LISTEN/NOTIFY` would remove it), webhooks are unsigned, and a delivery
  that hangs past its timeout is abandoned, not cancelled at the receiver.
- **Entry ordering relies on the database clock**: `created_at` comes from
  `clock_timestamp()`. If the DB clock stepped backwards, pagination and
  the "latest balance_after" check could misorder entries. A per-account
  sequence number would remove that dependency.
- **JSON numbers above 2^53** lose precision in JavaScript clients. Many
  payment APIs send amounts as strings for that reason.

Next steps, in order: Prometheus metrics and OpenTelemetry traces (transfer
latency, retry and dead-letter counts); signed webhooks plus a dead-letter
requeue endpoint; outbox retention; Redis-backed rate limiting; refresh tokens;
a holds/authorisations flow (reserve now, capture later), which is how card
and UPI payments actually work.

---

More: [docs/EDGE_CASES.md](docs/EDGE_CASES.md) (every case → test) ·
[docs/INTERVIEW.md](docs/INTERVIEW.md) (15 interview questions) ·
[api/openapi.yaml](api/openapi.yaml)
