# 15 interview questions about ledgerd

Short answers grounded in this codebase, with pointers to the code.

**1. Why store money as `int64` paise instead of `float64` or `NUMERIC`?**
Floats can't represent 0.1 exactly, so sums drift and two systems disagree
by fractions of a paisa. `int64` paise is exact and fast, and covers about
₹9.2e16, far beyond any wallet. Every addition is overflow-checked
(`addPaise` in `internal/ledger/money.go`), so a balance can't wrap negative.
`NUMERIC` would also be exact, but it is slower and pushes Go code toward
big-decimal types for no benefit with a single currency and fixed
precision.

**2. Walk me through a transfer.**
The handler decodes JSON strictly, then `ledger.Service.Transfer` checks
the key format, amount limits and self-transfer *before* opening a
transaction. Inside one READ COMMITTED transaction (`Service.idempotent` →
`Service.post`):
1. claim the idempotency key;
2. lock both accounts with `SELECT … FOR UPDATE` in ascending ID order;
3. check ownership, status, funds and the balance limit;
4. insert the transfer, update both balances, insert the debit and credit
   entries, insert the outbox event, and save the response under the key;
5. commit.
A deferred trigger re-checks at commit that the entries balance.

**3. How do you prevent two concurrent transfers from overspending an account?**
Row locks. `FOR UPDATE` makes the second transaction wait until the first
commits, and it then reads the *new* balance. `TestConcurrentOverdraft` fires
50 concurrent ₹0.30 withdrawals at ₹10.00: exactly 33 succeed. The
`CHECK (kind = 'system' OR balance >= 0)` constraint backs this up if the
code were ever wrong.

**4. Why lock in ascending ID order? Prove it works.**
A→B locking A then B, while B→A locks B then A, is a textbook deadlock:
each holds one lock and waits for the other. Sorting the two IDs means both
transactions request `min(A, B)` first, so one simply waits.
`TestOppositeTransfersDoNotDeadlock` runs 60 goroutines doing A→B and B→A
with retries *disabled* and asserts zero failures and zero retries.

**5. Why READ COMMITTED and not SERIALIZABLE?**
Correctness comes from explicit row locks on exactly the rows we change.
SERIALIZABLE would add serialization failures that need retrying for no
extra safety here. We still retry on `40001` and `40P01` (bounded, with
jitter, then 503 `contention`) as a safety net, in `Service.withRetry`.

**6. How does idempotency work under concurrency?**
The key is claimed in the same transaction as the transfer:
`INSERT … ON CONFLICT (user_id, key) DO UPDATE … WHERE expired`. A second
request with the same key blocks on the primary-key index until the first
commits, then reads the stored status and body and replays them byte for
byte. Because the claim rolls back with everything else, a crash leaves no
stuck key. A different request body produces a different SHA-256 hash →
422. Tested by `TestIdempotencyConcurrentSameKey` (25 goroutines, one key).

**7. Why store `insufficient_funds` under the key but not validation errors?**
A key means "this one attempt". If a failed payment weren't stored, a client
blindly retrying after a timeout, after the user topped up, would turn a
payment it believed had failed into one that succeeded. Validation errors and
404s never reached a money decision, so we don't store them and the client can
fix the request and reuse the key (`isStoredOutcome` in
`internal/ledger/errors.go`).

**8. Why are deposits transfers from a "system" account?**
So every movement is double-entry. The system account is the only one
allowed below zero; its negative balance is the total money that has
entered. The sum of all balances is therefore always 0, which
`ledgerd -reconcile` checks along with balance = sum of entries per
account.

**9. What does the database enforce on its own, and why bother?**
CHECK constraints (non-negative user balance, positive amounts, no
self-transfer, INR only), foreign keys, a unique `(user_id, key)`, triggers
that make `ledger_entries` and `transfers` append-only, and a *deferred
constraint trigger* that fails `COMMIT` unless each transfer has exactly one
matching debit and one matching credit. Application bugs happen; the
database is the last line of defence (`TestUnbalancedTransferCannotCommit`,
`TestLedgerIsAppendOnly`).

**10. Explain the outbox pattern and your delivery guarantee.**
The event row is written in the transfer's transaction, so it exists exactly
when the transfer does. A dispatcher claims due rows with
`UPDATE … WHERE id IN (SELECT … FOR UPDATE SKIP LOCKED)`, which pushes
`next_attempt_at` forward as a lease, but only as many as there are idle
workers. It sends them over a channel to N workers, which deliver, then
mark delivered or schedule a retry with exponential backoff and jitter,
dead-lettering after max attempts. The result is written with its own
deadline and fenced on the attempt number (`WHERE attempts = $n`), so a
worker whose lease expired cannot overwrite the new owner's result. It is
**at-least-once**: a crash after delivering but before marking means a
redelivery after the lease expires, so consumers dedupe on `event_id`.
Exactly-once would need the consumer's cooperation anyway.

**11. Why cursor pagination? What makes it stable?**
OFFSET reads and discards rows (slow on deep pages) and shifts when rows are
inserted (duplicates). The cursor is `(created_at, id)` of the last row; the
next page is `WHERE (created_at, id) < ($2, $3)` on a matching index.
`created_at` is `clock_timestamp()` taken after the account lock, so it
increases in commit order per account, and `id` breaks ties. Cursors are
HMAC-signed and bound to the account (`internal/ledger/cursor.go`).

**12. How does graceful shutdown work, and why in that order?**
On SIGTERM: (1) `/readyz` starts failing and we wait `SHUTDOWN_DELAY` so the
load balancer stops sending traffic; (2) `http.Server.Shutdown` stops
accepting and drains in-flight requests; (3) the outbox workers stop; each
finishes its current delivery and records the result; (4) the pool closes. Workers stop after HTTP because in-flight
transfers may still be writing outbox rows. Workers only ever hold events
they are already delivering, so nothing is left claimed-but-unstarted.
`TestGracefulShutdownUnderLoad`
checks that acknowledged transfers equal committed ones, and on kind 260/260
transfers succeeded across a rolling restart.

**13. Liveness vs readiness: why different?**
Liveness (`/healthz`) asks "is the process wedged?" and never touches the
DB. If it did, a DB outage would make Kubernetes restart every healthy pod,
fixing nothing. Readiness (`/readyz`) pings the DB and takes the pod out of
the Service. Its probe tolerates 3 misses with a 3s timeout, so a briefly
saturated pool doesn't trigger a cascade (a fix from the review pass).

**14. What JWT mistakes did you guard against?**
The parser accepts HS256 only, so `alg: none` and algorithm swaps are
rejected. `exp` and `iss` are required, `iat` can't be in the future, the
secret must be at least 32 bytes and the service refuses to start without it,
and a token for a deleted user is rejected because we check the user still
exists. Login runs one bcrypt comparison even for unknown emails (against a
dummy hash), so timing doesn't reveal registered emails
(`TestLoginDoesConstantWork`).

**15. What would break first at 100× load, and what would you change?**
Deposits all lock the single system-account row, so they serialise; shard
it into N sub-accounts or don't maintain a running balance on it. Next:
Postgres connections (add PgBouncer in session mode, or partition by
account), the per-request `UserExists` query (cache it), per-pod rate
limits (move to Redis), and outbox polling (switch to `LISTEN/NOTIFY`, add
retention). Measured today: ~2,172 transfers/s, p95 29 ms, all on one
laptop (`loadtest/RESULTS.md`).
