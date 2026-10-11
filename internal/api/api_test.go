package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/ledger"
)

func TestHTTPEndToEnd(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{})
	tok := s.login()
	a, b := s.newAccount(tok), s.newAccount(tok)

	if r := s.deposit(tok, a, "100000"); r.status != 201 {
		t.Fatalf("deposit: %d %s", r.status, r.body)
	}
	key := uuid.NewString()
	body := `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":25000}`
	first := s.call("POST", "/v1/transfers", tok, body, "Idempotency-Key", key)
	if first.status != 201 || first.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("transfer: %d %s", first.status, first.body)
	}
	// Same key, same JSON with different whitespace and key order: replay.
	reordered := `{ "amount": 25000, "to_account_id": "` + b + `", "from_account_id": "` + a + `" }`
	replay := s.call("POST", "/v1/transfers", tok, reordered, "Idempotency-Key", key)
	if replay.status != 201 || !bytes.Equal(replay.body, first.body) || replay.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %s (header %q)", replay.status, replay.body, replay.header.Get("Idempotent-Replayed"))
	}
	conflict := s.call("POST", "/v1/transfers", tok, strings.Replace(body, "25000", "25001", 1), "Idempotency-Key", key)
	if conflict.status != 422 || conflict.code() != "idempotency_key_reused" {
		t.Fatalf("conflict: %d %s", conflict.status, conflict.body)
	}

	var tr transferJSON
	first.json(&tr)
	if got := s.call("GET", "/v1/transfers/"+tr.ID.String(), tok, ""); got.status != 200 || !bytes.Equal(got.body, first.body) {
		t.Fatalf("GET transfer: %d %s", got.status, got.body)
	}
	var acct accountJSON
	s.call("GET", "/v1/accounts/"+a, tok, "").json(&acct)
	if acct.Balance != 75000 || acct.Currency != "INR" || acct.Status != "active" {
		t.Fatalf("account: %+v", acct)
	}
	var list struct{ Accounts []accountJSON }
	s.call("GET", "/v1/accounts", tok, "").json(&list)
	if len(list.Accounts) != 2 {
		t.Fatalf("list accounts: %+v", list)
	}

	// Pagination over HTTP.
	var page entriesPageJSON
	r := s.call("GET", "/v1/accounts/"+a+"/entries?limit=1", tok, "")
	r.json(&page)
	if r.status != 200 || len(page.Entries) != 1 || page.Entries[0].Amount != -25000 || page.NextCursor == nil {
		t.Fatalf("entries page 1: %d %s", r.status, r.body)
	}
	r = s.call("GET", "/v1/accounts/"+a+"/entries?limit=1&cursor="+*page.NextCursor, tok, "")
	page = entriesPageJSON{}
	r.json(&page)
	if len(page.Entries) != 1 || page.Entries[0].Amount != 100000 || page.NextCursor != nil {
		t.Fatalf("entries page 2: %s", r.body)
	}
	for _, q := range []string{"limit=0", "limit=-1", "limit=101", "limit=abc", "cursor=bogus", "cursor=" + strings.Repeat("A", 54)} {
		if r := s.call("GET", "/v1/accounts/"+a+"/entries?"+q, tok, ""); r.status != 400 {
			t.Errorf("entries?%s: %d %s", q, r.status, r.body)
		}
	}

	// Another user sees 404 for everything of ours (not 403).
	other := s.login()
	otherAcct := s.newAccount(other)
	for _, p := range []string{"/v1/accounts/" + a, "/v1/accounts/" + a + "/entries", "/v1/transfers/" + tr.ID.String()} {
		if r := s.call("GET", p, other, ""); r.status != 404 {
			t.Errorf("stranger GET %s: %d %s", p, r.status, r.body)
		}
	}
	steal := `{"from_account_id":"` + a + `","to_account_id":"` + otherAcct + `","amount":1}`
	if r := s.call("POST", "/v1/transfers", other, steal, "Idempotency-Key", uuid.NewString()); r.status != 404 || r.code() != "source_account_not_found" {
		t.Errorf("stranger moving our money: %d %s", r.status, r.body)
	}
	if r := s.deposit(other, a, "1"); r.status != 404 {
		t.Errorf("stranger depositing to our account: %d %s", r.status, r.body)
	}
}

func TestHTTPRequestValidation(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{deps: Deps{MaxBodyBytes: 512}})
	tok := s.login()
	a, b := s.newAccount(tok), s.newAccount(tok)
	s.deposit(tok, a, "1000")
	tr := func(amount string) string {
		return `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":` + amount + `}`
	}
	key := func() string { return uuid.NewString() }

	cases := []struct {
		name    string
		body    string
		headers []string
		status  int
		code    string
	}{
		{"amount zero", tr("0"), nil, 400, "amount_not_positive"},
		{"amount negative", tr("-100"), nil, 400, "amount_not_positive"},
		{"amount decimal", tr("100.5"), nil, 400, "amount_not_integer"},
		{"amount exponent", tr("1e2"), nil, 400, "amount_not_integer"},
		{"amount string", tr(`"100"`), nil, 400, "amount_wrong_type"},
		{"amount null", tr("null"), nil, 400, "amount_null"},
		{"amount missing", `{"from_account_id":"` + a + `","to_account_id":"` + b + `"}`, nil, 400, "amount_missing"},
		{"amount above int64", tr("9223372036854775808"), nil, 400, "amount_out_of_range"},
		{"amount over per-tx max", tr("10000001"), nil, 422, "amount_exceeds_limit"},
		{"self transfer", `{"from_account_id":"` + a + `","to_account_id":"` + a + `","amount":1}`, nil, 422, "same_account"},
		{"insufficient funds", tr("1001"), nil, 422, "insufficient_funds"},
		{"unknown field", `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":1,"memo":"x"}`, nil, 400, "unknown_field"},
		{"duplicate key", `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":1,"amount":999}`, nil, 400, "duplicate_key"},
		{"duplicate key, different case", `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":1,"AMOUNT":999}`, nil, 400, "duplicate_key"},
		{"wrong type for id", `{"from_account_id":123,"to_account_id":"` + b + `","amount":1}`, nil, 400, "invalid_field"},
		{"malformed json", `{"amount":`, nil, 400, "malformed_json"},
		{"trailing data", tr("1") + `{}`, nil, 400, "malformed_json"},
		{"array body", `[1,2]`, nil, 400, "invalid_body"},
		{"empty body", "", nil, 400, "empty_body"},
		{"whitespace body", "   ", nil, 400, "empty_body"},
		{"body over limit", `{"from_account_id":"` + strings.Repeat("x", 600) + `"}`, nil, 413, "body_too_large"},
		{"wrong content type", tr("1"), []string{"Content-Type", "text/plain"}, 415, "unsupported_media_type"},
		{"form content type", tr("1"), []string{"Content-Type", "application/x-www-form-urlencoded"}, 415, "unsupported_media_type"},
		{"json with charset is fine", tr("1"), []string{"Content-Type", "application/json; charset=utf-8"}, 201, ""},
		{"invalid uuid in body", `{"from_account_id":"not-a-uuid","to_account_id":"` + b + `","amount":1}`, nil, 400, "invalid_id"},
		{"uuid with braces", `{"from_account_id":"{` + a + `}","to_account_id":"` + b + `","amount":1}`, nil, 400, "invalid_id"},
		{"sql in uuid field", `{"from_account_id":"' OR 1=1 --","to_account_id":"` + b + `","amount":1}`, nil, 400, "invalid_id"},
		{"missing idempotency key", tr("1"), []string{"Idempotency-Key", ""}, 400, "idempotency_key_missing"},
		{"idempotency key with space", tr("1"), []string{"Idempotency-Key", "has space"}, 400, "idempotency_key_invalid"},
		{"idempotency key too long", tr("1"), []string{"Idempotency-Key", strings.Repeat("k", 256)}, 400, "idempotency_key_invalid"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := append([]string{"Idempotency-Key", key()}, c.headers...)
			var r resp
			if c.body == "" {
				r = s.call("POST", "/v1/transfers", tok, "", h...)
			} else {
				r = s.call("POST", "/v1/transfers", tok, c.body, h...)
			}
			if r.status != c.status || (c.code != "" && r.code() != c.code) {
				t.Fatalf("got %d %s, want %d %s", r.status, r.body, c.status, c.code)
			}
			if ct := r.header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type %q", ct)
			}
		})
	}

	for _, p := range []string{"/v1/accounts/not-a-uuid", "/v1/accounts/123", "/v1/transfers/x", "/v1/accounts/%27%20OR%201=1/entries"} {
		if r := s.call("GET", p, tok, ""); r.status != 400 || r.code() != "invalid_id" {
			t.Errorf("GET %s: %d %s, want 400 invalid_id (never 500)", p, r.status, r.body)
		}
	}
	if r := s.call("POST", "/v1/accounts", tok, `{"extra":1}`); r.status != 400 || r.code() != "unknown_field" {
		t.Errorf("create account with unknown field: %d %s", r.status, r.body)
	}
}

func TestHTTPAuthErrors(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{})
	cred := `{"email":"Case@Example.com","password":"correct-horse-42"}`
	if r := s.call("POST", "/v1/auth/signup", "", cred); r.status != 201 {
		t.Fatal(r.status, string(r.body))
	}
	checks := []struct {
		name, path, body string
		status           int
		code             string
	}{
		{"duplicate email, other case", "/v1/auth/signup", `{"email":"CASE@example.COM","password":"correct-horse-42"}`, 409, "email_taken"},
		{"weak password", "/v1/auth/signup", `{"email":"x@example.com","password":"short"}`, 400, "weak_password"},
		{"invalid email", "/v1/auth/signup", `{"email":"nope","password":"correct-horse-42"}`, 400, "invalid_email"},
		{"sql in email", "/v1/auth/signup", `{"email":"' OR 1=1 --","password":"correct-horse-42"}`, 400, "invalid_email"},
		{"wrong password", "/v1/auth/login", `{"email":"case@example.com","password":"wrong-horse-42"}`, 401, "invalid_credentials"},
		{"unknown email", "/v1/auth/login", `{"email":"ghost@example.com","password":"correct-horse-42"}`, 401, "invalid_credentials"},
	}
	for _, c := range checks {
		if r := s.call("POST", c.path, "", c.body); r.status != c.status || r.code() != c.code {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
	}
	// Wrong password and unknown email are indistinguishable byte for byte.
	r1 := s.call("POST", "/v1/auth/login", "", `{"email":"case@example.com","password":"wrong-horse-42"}`)
	r2 := s.call("POST", "/v1/auth/login", "", `{"email":"ghost@example.com","password":"wrong-horse-42"}`)
	if !bytes.Equal(r1.body, r2.body) {
		t.Errorf("login responses differ:\n%s\n%s", r1.body, r2.body)
	}

	r := s.call("POST", "/v1/auth/login", "", cred)
	var tok tokenJSON
	r.json(&tok)
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(tok.Token, claims); err != nil {
		t.Fatal(err)
	}
	sub, _ := claims["sub"].(string)

	expired, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject: sub, Issuer: "ledgerd", ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
	}).SignedString(testJWTSecret)
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.RegisteredClaims{
		Subject: sub, Issuer: "ledgerd", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	forged, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject: sub, Issuer: "ledgerd", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString([]byte("attacker-secret-attacker-secret!"))

	for name, auth := range map[string]string{
		"no header":     "",
		"basic scheme":  "Basic dXNlcjpwYXNz",
		"bearer, empty": "Bearer ",
		"malformed":     "Bearer abc.def",
		"expired":       "Bearer " + expired,
		"alg none":      "Bearer " + none,
		"wrong signing": "Bearer " + forged,
	} {
		// The real token is also passed as ?token=: query-string tokens are
		// ignored (they leak into logs and browser history).
		req, _ := http.NewRequest("GET", s.srv.URL+"/v1/accounts?token="+tok.Token, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := s.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != 401 || !strings.HasPrefix(res.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: %d (WWW-Authenticate %q)", name, res.StatusCode, res.Header.Get("WWW-Authenticate"))
		}
	}
	// lowercase "bearer" is accepted (schemes are case-insensitive).
	if r := s.call("GET", "/v1/accounts", "", "", "Authorization", "bearer "+tok.Token); r.status != 200 {
		t.Errorf("lowercase bearer: %d", r.status)
	}
	// A valid token for a user that no longer exists.
	if _, err := s.db.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, sub); err != nil {
		t.Fatal(err)
	}
	if r := s.call("GET", "/v1/accounts", tok.Token, ""); r.status != 401 {
		t.Errorf("deleted user's token: %d %s", r.status, r.body)
	}
}

func TestHTTPRateLimit(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{deps: Deps{RateLimitRPS: 1, RateLimitBurst: 3, AuthRateLimitRPS: 1, AuthRateLimitBurst: 3}})
	// signup + login use 2 of this IP's 3 auth tokens.
	tok := s.login()
	var last resp
	for range 5 {
		last = s.call("GET", "/v1/accounts", tok, "")
		if last.status == 429 {
			break
		}
	}
	if last.status != 429 || last.code() != "rate_limited" {
		t.Fatalf("expected 429, got %d %s", last.status, last.body)
	}
	ra, err := strconv.Atoi(last.header.Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("Retry-After = %q", last.header.Get("Retry-After"))
	}
	// Auth endpoints are limited per IP (slows password guessing): within a
	// handful of rapid attempts the IP's bucket must run dry.
	limited := false
	for range 6 {
		if r := s.call("POST", "/v1/auth/login", "", `{"email":"a@b.co","password":"x"}`); r.status == 429 {
			limited = r.header.Get("Retry-After") != ""
			break
		}
	}
	if !limited {
		t.Fatal("login was never rate limited per IP")
	}
}

// TestLoginLimitedPerEmail: rotating client IPs (a botnet) must not give
// unlimited guesses against one account. After 10 attempts on one email
// within the window the next is 429, while other emails are unaffected.
func TestLoginLimitedPerEmail(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{deps: Deps{TrustProxy: true}})
	cred := `{"email":"target@example.com","password":"correct-horse-42"}`
	if r := s.call("POST", "/v1/auth/signup", "", cred); r.status != 201 {
		t.Fatal(r.status)
	}
	wrong := `{"email":"Target@Example.com ","password":"guess-000000"}` // case and spacing vary
	for i := range 10 {
		ip := "203.0.113." + strconv.Itoa(i+1) // a different client IP every time
		if r := s.call("POST", "/v1/auth/login", "", wrong, "X-Forwarded-For", ip); r.status != 401 {
			t.Fatalf("attempt %d: %d %s", i+1, r.status, r.body)
		}
	}
	r := s.call("POST", "/v1/auth/login", "", cred, "X-Forwarded-For", "198.51.100.7")
	if r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Fatalf("11th attempt on the same email from a new IP: %d %s, want 429", r.status, r.body)
	}
	if r := s.call("POST", "/v1/auth/signup", "", `{"email":"other@example.com","password":"correct-horse-42"}`); r.status != 201 {
		t.Fatal(r.status)
	}
	if r := s.call("POST", "/v1/auth/login", "", `{"email":"other@example.com","password":"correct-horse-42"}`); r.status != 200 {
		t.Fatalf("a different email must not be affected: %d", r.status)
	}
}

func TestDemoLimitsOverHTTP(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{ledger: func(c *ledger.Config) { c.MaxAccountsPerUser = 2; c.DepositsDisabled = true }})
	tok := s.login()
	a := s.newAccount(tok)
	s.newAccount(tok)
	if r := s.call("POST", "/v1/accounts", tok, ""); r.status != 422 || r.code() != "account_limit_reached" {
		t.Fatalf("third account: %d %s", r.status, r.body)
	}
	if r := s.deposit(tok, a, "100"); r.status != 422 || r.code() != "deposits_disabled" {
		t.Fatalf("deposit while disabled: %d %s", r.status, r.body)
	}
}

func TestRateLimiterBuckets(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	l := newRateLimiter(1, 2)
	l.now = func() time.Time { return now }
	for i := range 2 {
		if ok, _ := l.allow("user:a"); !ok {
			t.Fatalf("request %d within burst rejected", i)
		}
	}
	ok, retry := l.allow("user:a")
	if ok || retry <= 0 || retry > time.Second {
		t.Fatalf("over burst: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.allow("user:b"); !ok {
		t.Fatal("buckets are not per key")
	}
	now = now.Add(time.Second)
	if ok, _ := l.allow("user:a"); !ok {
		t.Fatal("token not refilled after 1s")
	}
	now = now.Add(time.Hour)
	l.allow("user:c") // triggers the idle sweep
	if _, exists := l.buckets["user:a"]; exists {
		t.Fatal("idle bucket not evicted")
	}
}

func TestHTTPDatabaseOutage(t *testing.T) {
	t.Parallel()
	base := newStack(t, stackOpts{}) // provides a migrated database
	p, viaProxy := newProxy(t, base.db.URL)
	s := newStack(t, stackOpts{dbURL: viaProxy})
	tok := s.login()
	a, b := s.newAccount(tok), s.newAccount(tok)
	s.deposit(tok, a, "500")

	if r := s.call("GET", "/readyz", "", ""); r.status != 200 {
		t.Fatalf("readyz before outage: %d", r.status)
	}
	p.setUp(false)
	if r := s.call("GET", "/readyz", "", ""); r.status != 503 || r.code() != "not_ready" {
		t.Fatalf("readyz during outage: %d %s", r.status, r.body)
	}
	if r := s.call("GET", "/healthz", "", ""); r.status != 200 {
		t.Fatalf("liveness must not depend on the DB: %d", r.status)
	}
	body := `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":100}`
	r := s.call("POST", "/v1/transfers", tok, body, "Idempotency-Key", "outage-key")
	if r.status != 503 || r.header.Get("Retry-After") == "" {
		t.Fatalf("transfer during outage: %d %s, want 503 + Retry-After", r.status, r.body)
	}

	p.setUp(true)
	deadline := time.Now().Add(10 * time.Second)
	for s.call("GET", "/readyz", "", "").status != 200 {
		if time.Now().After(deadline) {
			t.Fatal("readyz did not recover after the database came back")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Nothing was written during the outage, so the same key now succeeds once.
	if r := s.call("POST", "/v1/transfers", tok, body, "Idempotency-Key", "outage-key"); r.status != 201 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("retry after recovery: %d %s", r.status, r.body)
	}
	var acct accountJSON
	s.call("GET", "/v1/accounts/"+a, tok, "").json(&acct)
	if acct.Balance != 400 {
		t.Fatalf("balance %d, want 400 (exactly one transfer)", acct.Balance)
	}
}

func TestHTTPSlowQueriesReturn503(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]stackOpts{
		"request timeout":   {deps: Deps{RequestTimeout: 300 * time.Millisecond}},
		"statement timeout": {stmtTTL: 300 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStack(t, o)
			tok := s.login()
			a, b := s.newAccount(tok), s.newAccount(tok)
			s.deposit(tok, a, "500")

			// Another session holds the account lock, so the transfer blocks.
			ctx := context.Background()
			tx, err := s.db.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, a); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			r := s.call("POST", "/v1/transfers", tok, `{"from_account_id":"`+a+`","to_account_id":"`+b+`","amount":1}`, "Idempotency-Key", uuid.NewString())
			if r.status != 503 || r.code() != "timeout" {
				t.Fatalf("got %d %s, want 503 timeout", r.status, r.body)
			}
			if el := time.Since(start); el > 3*time.Second {
				t.Fatalf("took %v: request hung instead of timing out", el)
			}
			_ = tx.Rollback(ctx)
			var n int
			s.db.Pool.QueryRow(ctx, `SELECT count(*) FROM transfers WHERE kind = 'transfer'`).Scan(&n) //nolint:errcheck
			if n != 0 {
				t.Fatal("timed-out transfer was committed")
			}
		})
	}
}

func TestMiddleware(t *testing.T) {
	t.Parallel()
	var logs syncBuf
	s := newStack(t, stackOpts{logs: &logs})
	s.api.mux.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) { panic("kaboom") })

	r := s.call("GET", "/boom", "", "")
	if r.status != 500 || r.code() != "internal" {
		t.Fatalf("panic: %d %s", r.status, r.body)
	}
	if !strings.Contains(logs.String(), "panic recovered") || !strings.Contains(logs.String(), "kaboom") {
		t.Error("panic not logged")
	}
	if strings.Contains(string(r.body), "kaboom") {
		t.Error("panic details leaked to the client")
	}
	if r := s.call("GET", "/healthz", "", ""); r.status != 200 {
		t.Fatal("server unusable after a panic")
	}

	r = s.call("GET", "/healthz", "", "", "X-Request-ID", "trace-123")
	if r.header.Get("X-Request-ID") != "trace-123" {
		t.Errorf("request id not propagated: %q", r.header.Get("X-Request-ID"))
	}
	r = s.call("GET", "/healthz", "", "", "X-Request-ID", "bad id with spaces <script>")
	if id := r.header.Get("X-Request-ID"); id == "" || strings.Contains(id, " ") {
		t.Errorf("unsafe request id echoed: %q", id)
	}
	for _, h := range []string{"X-Content-Type-Options", "X-Frame-Options", "Content-Security-Policy"} {
		if r.header.Get(h) == "" {
			t.Errorf("missing security header %s", h)
		}
	}

	// Access log: one structured line per request, no secrets.
	tok := s.login()
	s.call("GET", "/v1/accounts", tok, "")
	var found bool
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, `"path":"/v1/accounts"`) {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"request_id", "method", "status", "latency_ms", "user_id"} {
			if _, ok := entry[k]; !ok {
				t.Errorf("access log missing %s: %s", k, line)
			}
		}
		found = entry["user_id"] != ""
	}
	if !found {
		t.Error("no access log line with user_id for /v1/accounts")
	}
	if strings.Contains(logs.String(), tok) || strings.Contains(logs.String(), "correct-horse-42") {
		t.Error("token or password written to logs")
	}
}

func TestHTTPConcurrentSameIdempotencyKey(t *testing.T) {
	t.Parallel()
	s := newStack(t, stackOpts{})
	tok := s.login()
	a, b := s.newAccount(tok), s.newAccount(tok)
	s.deposit(tok, a, "1000")
	body := `{"from_account_id":"` + a + `","to_account_id":"` + b + `","amount":100}`
	key := uuid.NewString()

	var wg sync.WaitGroup
	results := make([]resp, 20)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = s.call("POST", "/v1/transfers", tok, body, "Idempotency-Key", key)
		}()
	}
	wg.Wait()
	originals := 0
	for _, r := range results {
		if r.status == 409 {
			continue
		}
		if r.status != 201 {
			t.Fatalf("status %d %s", r.status, r.body)
		}
		if r.header.Get("Idempotent-Replayed") == "" {
			originals++
		}
	}
	if originals != 1 {
		t.Fatalf("%d originals, want 1", originals)
	}
	var acct accountJSON
	s.call("GET", "/v1/accounts/"+a, tok, "").json(&acct)
	if acct.Balance != 900 {
		t.Fatalf("balance %d, want 900", acct.Balance)
	}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
