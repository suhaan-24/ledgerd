# Load test results

Measured on 2026-11-30. Raw k6 summary below, unedited.

| | |
|---|---|
| Command | `k6 run -e BASE_URL=http://localhost:8080 loadtest/transfer.js` (50 VUs, 60 s, `constant-vus`) |
| Target | `docker compose up` (app + Postgres 16 in Docker Desktop), started with `RATE_LIMIT_RPS=100000 RATE_LIMIT_BURST=100000` so the per-user limiter is not what gets measured; everything else default (`DB_MAX_CONNS=10`, bcrypt cost 12) |
| Machine | Apple M4 (10 cores), 16 GB RAM, macOS 27.2.1; Docker Desktop VM with 10 CPUs and 7.7 GiB; k6 v2.4.0 on the same machine |
| Workload | 20 users × 2 wallets; each VU moves 1-100 paise between its user's two wallets, new Idempotency-Key per request |

Notes on reading the numbers:

- k6's `{ name:transfer }` rate (1,719/s) divides by the total wall time,
  75.8 s, which includes ~16 s of `setup()` (40 bcrypt signups and logins).
  Over the 60 s load phase itself: 130,340 transfers / 60 s ≈ **2,172 transfers/s**.
- After the run, `make reconcile` reported
  `transfers=137617 entries=275234 total_balance=0 balance_mismatches=0 unbalanced_transfers=0`.
- Everything ran on one laptop (load generator, API and database share the
  same CPUs), so this is a lower bound and not a capacity plan.

```
  █ THRESHOLDS 

    http_req_duration{name:transfer}
    ✓ 'p(95)<500' p(95)=29.48ms

    http_req_failed
    ✓ 'rate<0.01' rate=0.00%

      {name:transfer}
      ✓ 'rate<0.01' rate=0.00%

    http_reqs{name:transfer}
    ✓ 'count>0' count=130340


  █ TOTAL RESULTS 

    checks_total.......: 130400  1720.285644/s
    checks_succeeded...: 100.00% 130400 out of 130400
    checks_failed......: 0.00%   0 out of 130400

    ✓ signup 201
    ✓ deposit 201
    ✓ transfer 201

    HTTP
    http_req_duration..............: avg=23.01ms min=1.06ms  med=21.85ms p(90)=26.85ms p(95)=29.5ms  p(99)=40.78ms max=410.86ms
      { expected_response:true }...: avg=23.01ms min=1.06ms  med=21.85ms p(90)=26.85ms p(95)=29.5ms  p(99)=40.78ms max=410.86ms
      { name:transfer }............: avg=22.91ms min=15.53ms med=21.86ms p(90)=26.84ms p(95)=29.48ms p(99)=40.6ms  max=144.64ms
    http_req_failed................: 0.00%  0 out of 130460
      { name:transfer }............: 0.00%  0 out of 130340
    http_reqs......................: 130460 1721.077186/s
      { name:transfer }............: 130340 1719.494101/s

    EXECUTION
    iteration_duration.............: avg=23ms    min=15.61ms med=21.95ms p(90)=26.94ms p(95)=29.58ms p(99)=40.72ms max=144.74ms
    iterations.....................: 130340 1719.494101/s
    vus............................: 50     min=0           max=50
    vus_max........................: 50     min=50          max=50

    NETWORK
    data_received..................: 80 MB  1.1 MB/s
    data_sent......................: 79 MB  1.0 MB/s
```
