# Edge cases

Every case below maps to a named Go test. **Pass** means that test exists and
passed under `go test -race ./...` against a real Postgres 16 at the commit
that last changed this file. Run one case with
`go test -race -run '<TestName>' ./...`.

Where the behaviour differs from the original spec, the row says so and why.

## Money and input validation

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| Amount `0`, `-100`, `-0` | 400 `amount_not_positive` | `TestParseAmount`, `TestHTTPRequestValidation` | ✅ |
| Amount `100.5`, `100.0`, `1e2` | 400 `amount_not_integer` | `TestParseAmount`, `TestHTTPRequestValidation` | ✅ |
| Amount `"100"` (string), bool, object, array | 400 `amount_wrong_type` | `TestParseAmount`, `TestHTTPRequestValidation` | ✅ |
| Amount `null` | 400 `amount_null` | `TestParseAmount`, `TestHTTPRequestValidation` | ✅ |
| Amount field missing | 400 `amount_missing` | `TestParseAmount`, `TestHTTPRequestValidation` | ✅ |
| Amount above int64 max | 400 `amount_out_of_range` | `TestParseAmount`, `TestHTTPRequestValidation` | ✅ |
| Arbitrary bytes as amount | Never panics; accepts only plain positive integer literals | `FuzzParseAmount` (one 30 s run: 5,011,050 executions; found the `\v` bug below) | ✅ |
| Balance near int64 max, deposit would overflow | 422 `amount_overflow`; balance unchanged, never wraps negative | `TestBalanceLimitAndOverflow`, `TestCheckedArithmeticNeverWraps` | ✅ |
| Amount above per-transaction maximum (`MAX_TRANSFER_PAISE`) | 422 `amount_exceeds_limit` | `TestTransferBusinessRules`, `TestHTTPRequestValidation` | ✅ |
| Destination would exceed per-account maximum (`MAX_BALANCE_PAISE`) | 422 `balance_limit_exceeded`; exactly at the limit is allowed | `TestBalanceLimitAndOverflow` | ✅ |
| Unknown JSON field | 400 `unknown_field` | `TestHTTPRequestValidation` | ✅ |
| Duplicate key (`"amount"` twice, `"amount"`/`"AMOUNT"`, `"password"`/`"paſsword"`, `"key"`/Kelvin-sign `"Key"`) | 400 `duplicate_key`. Keys are folded exactly as encoding/json matches them (Unicode simple folding), which would otherwise silently keep the last value | `TestHTTPRequestValidation`, `TestDuplicateKeysFoldLikeEncodingJSON`, `FuzzDecodeTransferRequest` | ✅ |
| Wrong JSON type for a field | 400 `invalid_field` | `TestHTTPRequestValidation` | ✅ |
| Malformed JSON, trailing data after the object | 400 `malformed_json` | `TestHTTPRequestValidation` | ✅ |
| Body is an array | 400 `invalid_body` | `TestHTTPRequestValidation` | ✅ |
| Empty or whitespace-only body | 400 `empty_body` | `TestHTTPRequestValidation` | ✅ |
| Body over `MAX_BODY_BYTES` | 413 `body_too_large` | `TestHTTPRequestValidation` | ✅ |
| `Content-Type` not JSON (`text/plain`, form) | 415 `unsupported_media_type`; `application/json; charset=utf-8` accepted | `TestHTTPRequestValidation` | ✅ |
| Arbitrary request bodies | Never panics; anything accepted is valid JSON with no duplicate keys and decodes identically with encoding/json | `FuzzDecodeTransferRequest` | ✅ |
| Invalid UUID in path (`/v1/accounts/123`, SQL text) | 400 `invalid_id`, never 500 | `TestHTTPRequestValidation` | ✅ |
| Invalid UUID in body (garbage, `{uuid}` braces, SQL text) | 400 `invalid_id` | `TestHTTPRequestValidation` | ✅ |

## Transfers

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| Transfer to the same account | 422 `same_account` (DB also has a CHECK) | `TestTransferBusinessRules`, `TestDatabaseConstraints` | ✅ |
| Source does not exist | 404 `source_account_not_found` | `TestTransferBusinessRules` | ✅ |
| Destination does not exist | 404 `destination_account_not_found` | `TestTransferBusinessRules` | ✅ |
| Caller does not own the source | **404**, not 403: the response is identical to "does not exist", so it never confirms another user's account ID is real. *Deliberate deviation from the spec's 403.* | `TestTransferBusinessRules`, `TestHTTPEndToEnd` | ✅ |
| Stranger sends transfers "from" (or deposits "into") your account | Rejected with 404 by a plain read **before** any row lock, so they cannot hold your account's lock and delay your payments | `TestStrangerCannotHoldYourAccountLock` | ✅ |
| System account used as a destination | 404 | `TestTransferBusinessRules` | ✅ |
| Insufficient funds / 1 paisa over balance | 422 `insufficient_funds` | `TestTransferBusinessRules`, `TestHTTPRequestValidation` | ✅ |
| Transfer of exactly the balance | Allowed; balance becomes exactly 0 | `TestTransferBusinessRules` | ✅ |
| Frozen or closed account, as source or destination | 422 `account_frozen` / `account_closed`, for transfers and deposits | `TestFrozenAndClosedAccounts` | ✅ |
| Any failed transfer | Zero side effects: no transfer, entries or outbox row, balances unchanged (only the idempotency outcome may be stored, see below) | `TestTransferBusinessRules`, `TestFrozenAndClosedAccounts` | ✅ |
| Every transfer is double-entry | Exactly 2 entries, −amount and +amount, summing to 0; deposits debit the system account | `TestTransferDoubleEntry` | ✅ |

## Concurrency (all under `-race`)

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| 100 goroutines × 20 random transfers among 5 accounts | Total conserved, no negative balance, 0 deadlocks, every committed transfer has 2 entries summing to 0, committed count = successful responses, reconciliation clean | `TestConcurrentRandomTransfers` (last run: 1,341 succeeded, 246 insufficient funds) | ✅ |
| A→B and B→A at the same time, 60 goroutines × 25 | No deadlock: run with retries **disabled**, 0 failures, 0 retries | `TestOppositeTransfersDoNotDeadlock` | ✅ |
| 50 concurrent withdrawals of 30 from a balance of 1000 | Exactly 33 succeed, 17 get `insufficient_funds`, 10 remains | `TestConcurrentOverdraft` | ✅ |
| Postgres reports a deadlock / serialization failure | Whole transaction retried with jittered exponential backoff (max 3 retries) | `TestRetriesDeadlockThenSucceeds` | ✅ |
| Retries exhausted | 503 `contention`, never 500, nothing written (failure injected after the first entry) | `TestRetriesExhaustedIs503NotPartial` | ✅ |
| Client disconnects during retry backoff | 503 `canceled` (found in review: was a raw context error, i.e. a 500) | `TestCancelDuringRetryBackoff` | ✅ |

## Idempotency

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| Missing `Idempotency-Key` | 400 `idempotency_key_missing` | `TestValidateIdempotencyKey`, `TestHTTPRequestValidation` | ✅ |
| Malformed key (space, control char, non-ASCII, >255) | 400 `idempotency_key_invalid` | `TestValidateIdempotencyKey`, `TestHTTPRequestValidation` | ✅ |
| Two users use the same key | Independent; both succeed | `TestIdempotencyKeysAreScopedPerUser` | ✅ |
| Same key + same body (also reordered/re-spaced JSON) | Identical status and body bytes, `Idempotent-Replayed: true`, money moved once | `TestIdempotentReplay`, `TestHTTPEndToEnd` | ✅ |
| Same key + different amount / destination / operation | 422 `idempotency_key_reused` | `TestIdempotencyKeyReusedWithDifferentBody`, `TestHTTPEndToEnd` | ✅ |
| 20-25 concurrent requests with one key | Exactly one transfer; the rest get the stored response (or 409 `request_in_progress`, a defensive path) | `TestIdempotencyConcurrentSameKey`, `TestHTTPConcurrentSameIdempotencyKey` | ✅ |
| Request failed validation or 404 | **Not stored**: the client can fix the request and reuse the key | `TestIdempotencyWhatIsStored`, `TestTransferBusinessRules` | ✅ |
| Request failed with insufficient funds | **Stored** and replayed even after a later top-up. Why: the key names one attempt with one outcome. Otherwise a blind retry after a timeout could turn a payment the client believes failed into one that succeeds. | `TestIdempotencyWhatIsStored` | ✅ |
| Key older than `IDEMPOTENCY_TTL` | Treated as new; cleanup job deletes expired rows | `TestIdempotencyKeyExpiryAndCleanup` | ✅ |
| Same-key request after an outage or client cancel | Key was rolled back with the transaction, so the retry executes once | `TestHTTPDatabaseOutage`, `TestClientCancelRollsBack` | ✅ |

## Auth and security

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| No `Authorization` header, `Basic` scheme, empty bearer | 401 + `WWW-Authenticate: Bearer` | `TestHTTPAuthErrors` | ✅ |
| Malformed, expired, wrong-signature, wrong-issuer, missing-`exp`, future-`iat` JWT | 401 | `TestAuthenticateRejects`, `TestHTTPAuthErrors` | ✅ |
| `alg: none` token | 401: parser accepts HS256 only | `TestAuthenticateRejects`, `TestHTTPAuthErrors` | ✅ |
| Token signed HS512 with the real secret | 401 (algorithm pinned) | `TestAuthenticateRejects` | ✅ |
| Valid token of a deleted user | 401 | `TestAuthenticateRejects`, `TestHTTPAuthErrors` | ✅ |
| Token passed in the query string | Ignored (401) | `TestHTTPAuthErrors` | ✅ |
| Duplicate signup email, different case | 409 `email_taken` | `TestSignupAndLogin`, `TestHTTPAuthErrors` | ✅ |
| Weak password (short, no digit, no letter, > 72 bytes) | 400 `weak_password` | `TestValidatePassword`, `TestHTTPAuthErrors` | ✅ |
| Non-ASCII / look-alike email (`аsha@` with Cyrillic а) | 400 `invalid_email` (homoglyph protection, added in review) | `TestNormalizeEmail` | ✅ |
| Login timing | Unknown email, malformed email and wrong password each do exactly one bcrypt comparison and return byte-identical bodies | `TestLoginDoesConstantWork`, `TestHTTPAuthErrors` | ✅ |
| Another user's account, entries, transfer | 404 | `TestGetTransferVisibility`, `TestHTTPEndToEnd` | ✅ |
| Rate limit exceeded (per user; separate tighter per-IP bucket on signup/login) | 429 `rate_limited` + `Retry-After` ≥ 1 | `TestHTTPRateLimit`, `TestRateLimiterBuckets` | ✅ |
| Password guessing from rotating IPs | At most 10 login attempts per email per 15 min, whatever the source IP; other emails unaffected | `TestLoginLimitedPerEmail` | ✅ |
| Public demo abuse | Max wallets per user and a daily cap on simulated deposits, both exact under concurrency (user row locked with `FOR NO KEY UPDATE`); deposits can be switched off | `TestDemoAbuseLimits`, `TestDemoLimitsOverHTTP`, `TestDemoLimitsConfig` | ✅ |
| SQL injection text in email, password, path, body, idempotency key | Stored or rejected as plain data; tables intact | `TestSQLInjectionStringsAreData`, `TestHTTPAuthErrors`, `TestHTTPRequestValidation`, `TestValidateIdempotencyKey` | ✅ |
| SQL built from non-constant strings anywhere in the code | None: a source scan rejects `fmt.Sprintf` SQL and any SQL literal concatenated with an identifier other than the fixed column lists. A heuristic, not a proof; parameterised queries are the real guarantee | `TestNoCodeMutatesLedgerHistory`, `TestSQLConcatenationDetector` | ✅ |
| Missing `JWT_SECRET` or `DATABASE_URL` | Refuses to start; both reported at once | `TestRunRefusesToStartWithoutSecrets`, `TestLoadReportsAllErrors` | ✅ |
| `JWT_SECRET` shorter than 32 bytes | Refuses to start; the value is not echoed | `TestRefusesShortJWTSecretWithoutEchoingIt`, `TestNewServiceRequiresLongSecret` | ✅ |
| Secrets in logs | DB password, JWT secret, bearer token and user password never logged | `TestRunExitsWhenDatabaseUnreachable`, `TestOpenPoolRetriesThenFails`, `TestMiddleware` | ✅ |
| Panic in a handler | 500 `internal`, details logged not returned, server keeps serving | `TestMiddleware` | ✅ |

## Pagination

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| `limit` 0, negative, 101, non-numeric | 400 `invalid_limit` (rejected rather than silently clamped) | `TestParseLimit`, `TestEntriesCursorValidation`, `TestHTTPEndToEnd` | ✅ |
| Tampered, truncated or forged cursor | 400 `invalid_cursor`: HMAC-signed and strict base64, so each cursor has exactly one valid spelling. Every single-character change of 200 random cursors is rejected | `TestCursorRoundTripAndTamper`, `TestEntriesCursorValidation`, `TestHTTPEndToEnd` | ✅ |
| Cursor from account A used on account B | 400 `invalid_cursor` | `TestCursorRoundTripAndTamper`, `TestEntriesCursorValidation` | ✅ |
| New entries inserted between page requests | No duplicates, no skips, strict newest-first order on `(created_at, id)` | `TestEntriesPaginationIsStable` | ✅ |

## Outbox and workers

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| Delivery keeps failing | Exponential backoff (gap ≥ base·2ⁿ⁻¹) with jitter, then `dead` after `OUTBOX_MAX_ATTEMPTS`; no further attempts | `TestFailingDeliveryBacksOffThenDeadLetters` | ✅ |
| Delivery times out (webhook hangs) | The timeout is still recorded (`last_error`), backs off, and dead-letters after max attempts: the result is written with its own deadline | `TestTimedOutDeliveriesAreRecordedAndDeadLettered` | ✅ |
| Two replicas polling the same table | 200 events, each delivered exactly once, never concurrently (`FOR UPDATE SKIP LOCKED` + lease) | `TestTwoReplicasNeverDeliverTheSameEventConcurrently` | ✅ |
| Slow webhook with more events than workers | No delivery starts after its lease expired: events are claimed only for idle workers, and config requires Lease > NotifyTimeout + MarkTimeout. "Never concurrently" holds as long as a delivery respects its timeout | `TestLeaseNeverExpiresBeforeDeliveryStarts`, `TestConfigValidation` | ✅ |
| Worker finishes after its lease expired and the event was re-claimed | Its result is ignored (marks are fenced on the attempt number), so it cannot overwrite the new owner | `TestMarksAreFencedByAttempt` | ✅ |
| Crash after delivering, before marking delivered | Redelivered after the lease expires (at-least-once); payload carries `event_id` for consumer dedupe | `TestCrashBeforeMarkRedelivers` | ✅ |
| Shutdown with a delivery in flight | In-flight delivery finishes and is recorded; nothing else was claimed (only idle workers get events), so the rest stay pending and due for another replica | `TestShutdownFinishesInFlightLeavesRestUntouched` | ✅ |
| Real transfer → event delivered | Outbox row written in the transfer's transaction, delivered by the worker pool | `TestTransferDoubleEntry`, `TestOutboxDeliversTransferEvents` | ✅ |
| Webhook non-2xx | Treated as failure and retried | `TestWebhookNotifier` | ✅ |
| Lease shorter than a delivery plus recording its result | Config rejected at startup | `TestConfigValidation` | ✅ |

## Infrastructure failures

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| Database unreachable at startup | Retries with exponential backoff + jitter, then exits non-zero with a `startup failed` log line | `TestOpenPoolRetriesThenFails`, `TestRunExitsWhenDatabaseUnreachable` | ✅ |
| SIGTERM while waiting for the database | Stops retrying immediately | `TestOpenPoolStopsRetryingOnCancel` | ✅ |
| Database connections killed mid-transaction | 503 `db_unavailable`, no partial write, pool recovers | `TestDatabaseDropsMidTransaction` | ✅ |
| Database goes away (TCP proxy cut) | `/readyz` 503, `/healthz` still 200, transfers 503 + `Retry-After`; `/readyz` recovers by itself; the retried key executes once | `TestHTTPDatabaseOutage` | ✅ |
| Client disconnects mid-transfer | Transaction rolls back; key not consumed | `TestClientCancelRollsBack` | ✅ |
| Query blocked on a lock beyond the request deadline / statement timeout | 503 `timeout` within the bound, nothing committed | `TestHTTPSlowQueriesReturn503`, `TestStatementTimeoutCancelsSlowQuery` | ✅ |
| SIGTERM under load (20 concurrent clients) | No non-201 responses; acknowledged = committed; new connections refused; exits 0 | `TestGracefulShutdownUnderLoad` | ✅ |
| SIGTERM, readiness | `/readyz` 503 during `SHUTDOWN_DELAY` while still serving | `TestReadinessFailsBeforeDraining` | ✅ |
| Rolling restart in Kubernetes under traffic | 260 / 260 transfers succeeded (verified on kind twice; see `deploy/k8s/README.md`) | manual, documented | ✅ |

## Data integrity (database-level safety net)

| Case | Expected behaviour | Test | Pass |
|---|---|---|---|
| User balance < 0, amount ≤ 0, entry amount 0, self-transfer, wrong currency, unknown status, missing owner | Rejected by CHECK constraints (23514) | `TestDatabaseConstraints` | ✅ |
| Dangling account / user references | Rejected by foreign keys (23503) | `TestDatabaseConstraints` | ✅ |
| Duplicate `(user_id, idempotency key)` | Rejected by primary key (23505) | `TestDatabaseConstraints` | ✅ |
| NOT NULL columns | Enforced (23502) | `TestDatabaseConstraints` | ✅ |
| Unbalanced transfer committed (1 entry, entries not summing to 0, no entries) | COMMIT fails: deferred constraint trigger | `TestUnbalancedTransferCannotCommit` | ✅ |
| UPDATE / DELETE / TRUNCATE on `ledger_entries` or `transfers` | Rejected by triggers (append-only) | `TestLedgerIsAppendOnly` | ✅ |
| No code path updates or deletes ledger history | Source scan finds none | `TestNoCodeMutatesLedgerHistory` | ✅ |
| Reconciliation | Recomputes every balance from entries; clean after the concurrency, property and load tests; reports a planted mismatch exactly; CLI exits 1 on mismatch | `TestReconcileDetectsCorruption`, `TestReconcileCommand`, `TestConcurrentRandomTransfers`, `TestPropertyRandomOperations` | ✅ |
| Random sequences of deposits/transfers (4 seeds × 250 ops) | DB matches an in-memory model at every step; system account = −(sum of user balances) | `TestPropertyRandomOperations` | ✅ |
| Migrations | Up → down → up round trip; re-running up is a no-op; two replicas starting together apply once (advisory lock, seen on kind) | `TestMigrationsRoundTrip` | ✅ |

## Bugs found while testing

| Found by | Bug | Fix | Regression test |
|---|---|---|---|
| Fuzzing | `ParseAmount` trimmed `\v`/`\f` (Unicode whitespace) around numbers; JSON allows only space, tab, CR, LF | Trim exactly the JSON whitespace set | `FuzzParseAmount` seed corpus (`testdata/fuzz`) |
| Self-review | Client disconnect during retry backoff returned a raw context error → 500 | Map to `canceled` / `timeout` (503) | `TestCancelDuringRetryBackoff` (fails without the fix) |
| Self-review | `-reconcile` inherited the 5 s request `statement_timeout`, so it would fail on a large ledger | `SET LOCAL statement_timeout = '15min'` inside its read-only transaction | none: forcing a >5 s scan in a test is impractical |
| Self-review | Readiness probe used Kubernetes' 1 s default timeout and failed on the first miss; a briefly saturated pool could pull healthy pods out | `timeoutSeconds: 3`, `failureThreshold: 3` | Re-verified on kind |
| Self-review | `-healthcheck` ignored `HTTP_ADDR` | Use its port when set | `TestHealthcheckFlag` |
| Independent review | **Flaky test, ~1 run in 16**: non-strict base64 ignores the last character's spare bits, so one "tampered" cursor decoded to the same bytes | Strict base64 for cursors; test now exhaustive and deterministic; CI runs unit tests 20× | `TestCursorRoundTripAndTamper` (fails on the first cursor without the fix) |
| Independent review | **Outbox: timed-out deliveries never recorded**: the result was written with the delivery's already-expired deadline, so the event never backed off or dead-lettered | Separate `MarkTimeout` deadline for bookkeeping | `TestTimedOutDeliveriesAreRecordedAndDeadLettered` (never reaches `dead` without the fix) |
| Independent review | **Outbox: lease could expire before delivery started**: a 32-event batch queued behind 4 slow workers | Claim only for idle workers; Lease > NotifyTimeout + MarkTimeout; fenced marks | `TestLeaseNeverExpiresBeforeDeliveryStarts` (6 of 18 started late with old behaviour), `TestMarksAreFencedByAttempt` |
| Independent review | Source row locked before the ownership check (a stranger could hold your lock) | Ownership checked with a plain read before locking | `TestStrangerCannotHoldYourAccountLock` |
| Independent review | Duplicate-key guard used `strings.ToLower`; `"paſsword"` slipped past it and encoding/json decoded it as `password` | Fold keys exactly like encoding/json | `TestDuplicateKeysFoldLikeEncodingJSON` |
| Independent review | Login: 10 guesses/s per IP, nothing per account; public demo let anyone mint unlimited money | Tighter auth bucket, per-email login limit, wallet and daily deposit caps | `TestLoginLimitedPerEmail`, `TestDemoAbuseLimits` |
| Independent review | CI used Go 1.26.0 (known stdlib CVEs); test-only deps flagged by govulncheck | CI on latest 1.26.x + govulncheck step; deps upgraded (govulncheck: no vulnerabilities) | CI |
| Our own concurrency test, while fixing the above | **Deadlock**: the daily-cap user lock used `FOR UPDATE`, which conflicts with the `FOR KEY SHARE` lock the idempotency-key foreign key already holds on the user row | `FOR NO KEY UPDATE` (conflicts with itself, not with KEY SHARE) | `TestDemoAbuseLimits` |
| Self-check | CI workflow was missing from an early commit (a failed `rm` short-circuited `&&`) | Recreated | — |
