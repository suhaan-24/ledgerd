// Demo client for the ledgerd API. Vanilla JS, no build step.
// Everything rendered from the API goes through textContent (never
// innerHTML), so data cannot inject markup. The token lives only in memory.
'use strict';

const $ = (id) => document.getElementById(id);
let token = null;
let entriesAccount = null;
let entriesCursor = null;

// ---- money: integer paise only, no floating point ----

// "12.5" -> 1250, "500" -> 50000. Rejects more than 2 decimals.
function toPaise(text) {
  const m = /^\s*(\d+)(?:\.(\d{1,2}))?\s*$/.exec(text);
  if (!m) throw new Error('Enter an amount like 500 or 12.50');
  const paise = BigInt(m[1]) * 100n + BigInt((m[2] || '').padEnd(2, '0'));
  if (paise <= 0n || paise > BigInt(Number.MAX_SAFE_INTEGER)) throw new Error('Amount out of range');
  return Number(paise);
}

// 1234567 -> "₹12,345.67" (Indian digit grouping).
function formatINR(paise) {
  const neg = paise < 0;
  const abs = BigInt(Math.abs(paise));
  const rupees = (abs / 100n).toString();
  const rest = (abs % 100n).toString().padStart(2, '0');
  const last3 = rupees.slice(-3);
  const head = rupees.slice(0, -3).replace(/\B(?=(\d{2})+(?!\d))/g, ',');
  return (neg ? '−' : '') + '₹' + (head ? head + ',' : '') + last3 + '.' + rest;
}

// ---- API ----

async function api(method, path, body, headers = {}) {
  const h = { ...headers };
  if (token) h.Authorization = 'Bearer ' + token;
  if (body !== undefined) h['Content-Type'] = 'application/json';
  const res = await fetch(path, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body) });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const e = new Error(data.error ? `${data.error.message} (${data.error.code})` : `HTTP ${res.status}`);
    e.status = res.status;
    throw e;
  }
  return { data, replayed: res.headers.get('Idempotent-Replayed') === 'true' };
}

// POST with one Idempotency-Key that is reused if the request fails on the
// network (no response at all), so a retry can never move money twice.
async function idempotentPost(path, body) {
  const key = crypto.randomUUID();
  for (let attempt = 1; ; attempt++) {
    try {
      return await api('POST', path, body, { 'Idempotency-Key': key });
    } catch (e) {
      const transient = e.status === undefined || e.status === 503;
      if (!transient || attempt === 3) throw e;
      await new Promise((r) => setTimeout(r, 300 * attempt));
    }
  }
}

function say(text, ok = true) {
  $('msg').textContent = text;
  $('msg').className = ok ? 'ok' : 'err';
}

function cell(text, cls) {
  const td = document.createElement('td');
  td.textContent = text;
  if (cls) td.className = cls;
  return td;
}

// ---- views ----

async function loadWallets() {
  const { data } = await api('GET', '/v1/accounts');
  const tbody = $('wallets');
  tbody.replaceChildren();
  for (const sel of [$('deposit-to'), $('transfer-from')]) sel.replaceChildren();
  if (data.accounts.length === 0) {
    const tr = document.createElement('tr');
    tr.append(cell('No wallets yet. Create one.', 'muted'));
    tbody.append(tr);
  }
  for (const a of data.accounts) {
    const tr = document.createElement('tr');
    const id = cell(a.id);
    id.style.fontFamily = 'monospace';
    id.style.fontSize = '12px';
    const btn = document.createElement('button');
    btn.className = 'ghost';
    btn.textContent = 'Entries';
    btn.addEventListener('click', () => showEntries(a.id, true));
    const actions = document.createElement('td');
    actions.append(btn);
    tr.append(id, cell(a.status), cell(formatINR(a.balance), 'num'), actions);
    tbody.append(tr);
    for (const sel of [$('deposit-to'), $('transfer-from')]) {
      const opt = document.createElement('option');
      opt.value = a.id;
      opt.textContent = `${a.id.slice(0, 8)}… (${formatINR(a.balance)})`;
      sel.append(opt);
    }
  }
}

async function showEntries(accountId, reset) {
  if (reset) {
    entriesAccount = accountId;
    entriesCursor = null;
    $('entries').replaceChildren();
    $('entries-for').textContent = accountId;
    $('entries-section').hidden = false;
  }
  const q = new URLSearchParams({ limit: '10' });
  if (entriesCursor) q.set('cursor', entriesCursor);
  const { data } = await api('GET', `/v1/accounts/${encodeURIComponent(accountId)}/entries?${q}`);
  for (const e of data.entries) {
    const tr = document.createElement('tr');
    tr.append(
      cell(new Date(e.created_at).toLocaleString()),
      cell(e.transfer_id.slice(0, 8) + '…'),
      cell(formatINR(e.amount), 'num'),
      cell(formatINR(e.balance_after), 'num'),
    );
    $('entries').append(tr);
  }
  entriesCursor = data.next_cursor;
  $('more').hidden = !entriesCursor;
}

async function refresh() {
  await loadWallets();
  if (entriesAccount) await showEntries(entriesAccount, true);
}

// ---- events ----

function handle(fn) {
  return async (ev) => {
    ev.preventDefault?.();
    try { await fn(ev); } catch (e) { say(e.message, false); }
  };
}

$('auth-form').addEventListener('submit', handle(async (ev) => {
  const action = ev.submitter?.dataset.action || 'login';
  const creds = { email: $('email').value, password: $('password').value };
  if (action === 'signup') await api('POST', '/v1/auth/signup', creds);
  const { data } = await api('POST', '/v1/auth/login', creds);
  token = data.token;
  $('password').value = '';
  $('auth').hidden = true;
  $('app').hidden = false;
  $('logout').hidden = false;
  say(action === 'signup' ? 'Account created and logged in.' : 'Logged in.');
  await loadWallets();
}));

$('logout').addEventListener('click', () => {
  token = null;
  entriesAccount = null;
  $('app').hidden = true;
  $('auth').hidden = false;
  $('logout').hidden = true;
  $('entries-section').hidden = true;
  say('Logged out.');
});

$('new-wallet').addEventListener('click', handle(async () => {
  const { data } = await api('POST', '/v1/accounts');
  say(`Wallet ${data.id} created.`);
  await loadWallets();
}));

$('deposit-form').addEventListener('submit', handle(async () => {
  const amount = toPaise($('deposit-amount').value);
  const { replayed } = await idempotentPost(`/v1/accounts/${encodeURIComponent($('deposit-to').value)}/deposit`, { amount });
  say(`Deposited ${formatINR(amount)}${replayed ? ' (replayed)' : ''}.`);
  $('deposit-amount').value = '';
  await refresh();
}));

$('transfer-form').addEventListener('submit', handle(async () => {
  const amount = toPaise($('transfer-amount').value);
  const body = { from_account_id: $('transfer-from').value, to_account_id: $('transfer-to').value.trim(), amount };
  const { data } = await idempotentPost('/v1/transfers', body);
  say(`Sent ${formatINR(amount)}. Transfer ${data.id}.`);
  $('transfer-amount').value = '';
  await refresh();
}));

$('more').addEventListener('click', handle(() => showEntries(entriesAccount, false)));
