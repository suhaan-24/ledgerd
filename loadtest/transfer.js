// k6 load test for POST /v1/transfers.
//
//   k6 run -e BASE_URL=http://localhost:8080 loadtest/transfer.js
//
// Run the server with rate limits raised, or the limiters (10 rps per user,
// 1 rps per IP for signup/login) will be what you measure:
//   RATE_LIMIT_RPS=100000 RATE_LIMIT_BURST=100000 \
//   AUTH_RATE_LIMIT_RPS=100000 AUTH_RATE_LIMIT_BURST=100000 docker compose up -d --build
//
// setup() creates USERS users, each with two wallets funded with ₹1,00,000.
// Each VU belongs to one user and moves 1-100 paise back and forth between
// that user's two wallets with a fresh Idempotency-Key per request. Users
// are spread across VUs so lock contention is realistic (several VUs share
// a pair of rows) without every request queueing on one row.
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const BASE = __ENV.BASE_URL || 'http://localhost:8080';
const USERS = parseInt(__ENV.USERS || '20', 10);

export const options = {
  scenarios: {
    transfers: {
      executor: 'constant-vus',
      vus: parseInt(__ENV.VUS || '50', 10),
      duration: __ENV.DURATION || '60s',
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.01'],
    'http_req_duration{name:transfer}': ['p(95)<500'],
    // Listed so the summary shows transfer-only counts, excluding setup().
    'http_reqs{name:transfer}': ['count>0'],
    'http_req_failed{name:transfer}': ['rate<0.01'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

const insufficient = new Counter('transfers_insufficient_funds');

const json = { 'Content-Type': 'application/json' };

export function setup() {
  const users = [];
  const run = Date.now();
  for (let i = 0; i < USERS; i++) {
    const cred = JSON.stringify({ email: `load-${run}-${i}@example.com`, password: 'correct-horse-42' });
    check(http.post(`${BASE}/v1/auth/signup`, cred, { headers: json }), { 'signup 201': (r) => r.status === 201 });
    const token = http.post(`${BASE}/v1/auth/login`, cred, { headers: json }).json('token');
    const auth = { ...json, Authorization: `Bearer ${token}` };
    const a = http.post(`${BASE}/v1/accounts`, null, { headers: auth }).json('id');
    const b = http.post(`${BASE}/v1/accounts`, null, { headers: auth }).json('id');
    for (const acct of [a, b]) {
      const dep = http.post(`${BASE}/v1/accounts/${acct}/deposit`, JSON.stringify({ amount: 10000000 }),
        { headers: { ...auth, 'Idempotency-Key': crypto.randomUUID() } });
      check(dep, { 'deposit 201': (r) => r.status === 201 });
    }
    users.push({ token, a, b });
  }
  return { users };
}

export default function (data) {
  const u = data.users[(__VU - 1) % data.users.length];
  const forward = Math.random() < 0.5;
  const body = JSON.stringify({
    from_account_id: forward ? u.a : u.b,
    to_account_id: forward ? u.b : u.a,
    amount: 1 + Math.floor(Math.random() * 100),
  });
  const res = http.post(`${BASE}/v1/transfers`, body, {
    headers: { ...json, Authorization: `Bearer ${u.token}`, 'Idempotency-Key': crypto.randomUUID() },
    tags: { name: 'transfer' },
  });
  if (res.status === 422) insufficient.add(1);
  check(res, { 'transfer 201': (r) => r.status === 201 });
}
