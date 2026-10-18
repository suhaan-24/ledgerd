package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/testdb"
)

const testSecret = "main-test-secret-0123456789abcdef"

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func baseEnv(dbURL, addr string, extra map[string]string) func(string) string {
	m := map[string]string{
		"DATABASE_URL": dbURL, "HTTP_ADDR": addr, "JWT_SECRET": testSecret,
		"BCRYPT_COST": "4", "RATE_LIMIT_RPS": "100000", "RATE_LIMIT_BURST": "100000",
		"AUTH_RATE_LIMIT_RPS": "100000", "AUTH_RATE_LIMIT_BURST": "100000",
	}
	for k, v := range extra {
		m[k] = v
	}
	return envMap(m)
}

// syncBuffer is a bytes.Buffer safe for the server goroutine to write while
// the test reads (the race detector would flag a plain Buffer).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunRefusesToStartWithoutSecrets(t *testing.T) {
	t.Parallel()
	err := run(context.Background(), nil, envMap(nil), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") || !strings.Contains(err.Error(), "JWT_SECRET is required") {
		t.Fatalf("err = %v, want both DATABASE_URL and JWT_SECRET reported", err)
	}
}

func TestRunExitsWhenDatabaseUnreachable(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	err := run(context.Background(), nil, baseEnv(
		"postgres://u:canary-s3cret@127.0.0.1:1/db?sslmode=disable&connect_timeout=1", "127.0.0.1:0",
		map[string]string{"DB_CONNECT_ATTEMPTS": "2"}), &logs)
	if err == nil {
		t.Fatal("expected startup to fail")
	}
	if !strings.Contains(logs.String(), `"msg":"startup failed"`) {
		t.Errorf("no clear startup-failed log line:\n%s", logs.String())
	}
	for _, secret := range []string{"canary-s3cret", testSecret} {
		if strings.Contains(logs.String(), secret) || strings.Contains(err.Error(), secret) {
			t.Errorf("secret %q leaked into logs or error", secret)
		}
	}
}

type server struct {
	t      *testing.T
	base   string
	cancel context.CancelFunc
	done   chan error
	logs   *syncBuffer
}

func startServer(t *testing.T, dbURL string, extra map[string]string) *server {
	t.Helper()
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{t: t, base: "http://" + addr, cancel: cancel, done: make(chan error, 1), logs: &syncBuffer{}}
	go func() { s.done <- run(ctx, nil, baseEnv(dbURL, addr, extra), s.logs) }()
	t.Cleanup(cancel)
	waitForOK(t, s.base+"/healthz")
	return s
}

func (s *server) post(path, token, body string, headers ...string) (int, []byte, error) {
	req, _ := http.NewRequest(http.MethodPost, s.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, b, err
}

func (s *server) mustPost(path, token, body string, want int, headers ...string) []byte {
	s.t.Helper()
	status, b, err := s.post(path, token, body, headers...)
	if err != nil || status != want {
		s.t.Fatalf("POST %s: %d %s %v", path, status, b, err)
	}
	return b
}

func (s *server) setup() (token, a, b string) {
	s.t.Helper()
	cred := `{"email":"load@example.com","password":"correct-horse-42"}`
	s.mustPost("/v1/auth/signup", "", cred, 201)
	var tok struct{ Token string }
	_ = json.Unmarshal(s.mustPost("/v1/auth/login", "", cred, 200), &tok)
	var acct struct{ ID string }
	_ = json.Unmarshal(s.mustPost("/v1/accounts", tok.Token, "", 201), &acct)
	a = acct.ID
	_ = json.Unmarshal(s.mustPost("/v1/accounts", tok.Token, "", 201), &acct)
	b = acct.ID
	s.mustPost("/v1/accounts/"+a+"/deposit", tok.Token, `{"amount":1000000}`, 201, "Idempotency-Key", uuid.NewString())
	return tok.Token, a, b
}

// TestGracefulShutdownUnderLoad sends SIGTERM (cancels ctx) while 20
// clients are hammering POST /v1/transfers, then checks:
//   - no client ever got a 5xx (in-flight requests completed normally);
//   - every 201 the clients received is a committed transfer, and there is
//     no committed transfer the clients did not get a 201 for;
//   - new connections are refused afterwards;
//   - run() returned nil within the grace period.
func TestGracefulShutdownUnderLoad(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	s := startServer(t, db.URL, map[string]string{"SHUTDOWN_TIMEOUT": "10s"})
	tok, a, b := s.setup()

	var ok, bad atomic.Int64
	var badSample atomic.Value
	stopClients := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopClients:
					return
				default:
				}
				status, body, err := s.post("/v1/transfers", tok,
					`{"from_account_id":"`+a+`","to_account_id":"`+b+`","amount":1}`, "Idempotency-Key", uuid.NewString())
				if err != nil {
					return // connection refused/closed once the server stops accepting
				}
				if status == http.StatusCreated {
					ok.Add(1)
				} else {
					bad.Add(1)
					badSample.Store(string(body))
				}
			}
		}()
	}
	time.Sleep(400 * time.Millisecond)
	start := time.Now()
	s.cancel() // SIGTERM
	select {
	case err := <-s.done:
		if err != nil {
			t.Fatalf("run returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("did not exit within the grace period")
	}
	close(stopClients)
	wg.Wait()
	t.Logf("shutdown took %v with %d transfers acknowledged", time.Since(start), ok.Load())

	if bad.Load() != 0 {
		t.Fatalf("%d non-201 responses during shutdown, e.g. %v", bad.Load(), badSample.Load())
	}
	var committed int64
	if err := db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM transfers WHERE kind = 'transfer'`).Scan(&committed); err != nil {
		t.Fatal(err)
	}
	if committed != ok.Load() || committed == 0 {
		t.Fatalf("committed=%d acknowledged=%d: must be equal and non-zero", committed, ok.Load())
	}
	if _, err := http.Get(s.base + "/healthz"); err == nil {
		t.Fatal("server still accepting connections after shutdown")
	}
	if !strings.Contains(s.logs.String(), "shutdown complete") || !strings.Contains(s.logs.String(), "outbox processor stopped") {
		t.Errorf("shutdown sequence not logged:\n%s", tail(s.logs.String(), 5))
	}
}

func TestReadinessFailsBeforeDraining(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	s := startServer(t, db.URL, map[string]string{"SHUTDOWN_DELAY": "1s"})
	s.cancel()
	time.Sleep(200 * time.Millisecond) // inside the delay window
	res, err := http.Get(s.base + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("readyz during shutdown delay = %d, want 503", res.StatusCode)
	}
	res, err = http.Get(s.base + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("still serving during the delay: %v", err)
	}
	_ = res.Body.Close()
	if err := <-s.done; err != nil {
		t.Fatal(err)
	}
}

func TestOutboxDeliversTransferEvents(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	s := startServer(t, db.URL, map[string]string{"OUTBOX_POLL_INTERVAL": "20ms"})
	s.setup()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pending int
		_ = db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE status <> 'delivered'`).Scan(&pending)
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("outbox events not delivered")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(s.logs.String(), `"msg":"notification delivered"`) || !strings.Contains(s.logs.String(), `"type":"deposit.completed"`) {
		t.Errorf("no delivery log:\n%s", tail(s.logs.String(), 5))
	}
}

func TestReconcileCommand(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	s := startServer(t, db.URL, nil)
	s.setup()
	s.cancel()
	if err := <-s.done; err != nil {
		t.Fatal(err)
	}

	var out syncBuffer
	if err := run(context.Background(), []string{"-reconcile"}, baseEnv(db.URL, "", nil), &out); err != nil {
		t.Fatalf("clean ledger: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "balance_mismatches=0") {
		t.Errorf("report: %s", out.String())
	}
	if _, err := db.Pool.Exec(context.Background(), `UPDATE accounts SET balance = balance + 1 WHERE kind = 'user' AND balance > 0`); err != nil {
		t.Fatal(err)
	}
	out = syncBuffer{}
	err := run(context.Background(), []string{"-reconcile"}, baseEnv(db.URL, "", nil), &out)
	if !errors.Is(err, errReconcileFailed) || !strings.Contains(out.String(), "MISMATCH") {
		t.Fatalf("corrupted ledger: err=%v\n%s", err, out.String())
	}
}

func TestHealthcheckFlag(t *testing.T) {
	t.Parallel()
	db := testdb.New(t)
	s := startServer(t, db.URL, nil)
	port := s.base[strings.LastIndex(s.base, ":")+1:]
	if err := run(context.Background(), []string{"-healthcheck"}, envMap(map[string]string{"PORT": port}), io.Discard); err != nil {
		t.Fatalf("healthcheck against a live server: %v", err)
	}
	// HTTP_ADDR wins over PORT, exactly like the server's own config.
	if err := run(context.Background(), []string{"-healthcheck"}, envMap(map[string]string{"PORT": "1", "HTTP_ADDR": "127.0.0.1:" + port}), io.Discard); err != nil {
		t.Fatalf("healthcheck must follow HTTP_ADDR: %v", err)
	}
	if err := run(context.Background(), []string{"-healthcheck"}, envMap(map[string]string{"PORT": "1"}), io.Discard); err == nil {
		t.Fatal("healthcheck against a dead port succeeded")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitForOK(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(url); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s never became ready", url)
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
