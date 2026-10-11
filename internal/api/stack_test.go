package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/suhaan-24/ledgerd/internal/auth"
	"github.com/suhaan-24/ledgerd/internal/ledger"
	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/internal/testdb"
)

var testJWTSecret = []byte("api-test-secret-0123456789abcdef")

type stackOpts struct {
	deps    Deps
	dbURL   string // override (e.g. through a proxy)
	ledger  func(*ledger.Config)
	logs    io.Writer
	stmtTTL time.Duration
}

// stack is the full application over real HTTP and a real database.
type stack struct {
	t   *testing.T
	db  *testdb.DB
	srv *httptest.Server
	api *Server
	st  *store.Store
}

func newStack(t *testing.T, o stackOpts) *stack {
	t.Helper()
	db := testdb.New(t)
	url := db.URL
	if o.dbURL != "" {
		url = o.dbURL
	}
	pool, err := store.OpenPool(context.Background(), url, store.PoolOptions{MaxConns: 20, StatementTimeout: o.stmtTTL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	st := store.New(pool)

	authSvc, err := auth.NewService(st, auth.Config{JWTSecret: testJWTSecret, TokenTTL: time.Hour, BcryptCost: bcrypt.MinCost})
	if err != nil {
		t.Fatal(err)
	}
	lcfg := ledger.Config{
		MaxTransferPaise: 10_000_000, MaxBalancePaise: 1_000_000_000, IdempotencyTTL: time.Hour,
		MaxRetries: 3, CursorKey: []byte("api-test-cursor-key-0123456789ab"),
	}
	if o.ledger != nil {
		o.ledger(&lcfg)
	}
	logs := o.logs
	if logs == nil {
		logs = io.Discard
	}
	d := o.deps
	d.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	d.DB, d.Auth, d.Ledger = st, authSvc, ledger.NewService(st, lcfg, EncodeOutcome)
	if d.RateLimitRPS == 0 {
		d.RateLimitRPS, d.RateLimitBurst = 1000, 1000
	}
	if d.AuthRateLimitRPS == 0 {
		d.AuthRateLimitRPS, d.AuthRateLimitBurst = 1000, 1000
	}
	s := New(d)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &stack{t: t, db: db, srv: srv, api: s, st: st}
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) code() string {
	var b errorBody
	_ = json.Unmarshal(r.body, &b)
	return b.Error.Code
}

func (r resp) json(v any) {
	if err := json.Unmarshal(r.body, v); err != nil {
		panic(err)
	}
}

// call sends a request. headers alternate name, value.
func (s *stack) call(method, path, token, body string, headers ...string) resp {
	s.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, s.srv.URL+path, rdr)
	if err != nil {
		s.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i+1] == "" {
			req.Header.Del(headers[i])
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	res, err := s.srv.Client().Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, header: res.Header, body: b}
}

// login signs up a fresh user and returns a token.
func (s *stack) login() string {
	s.t.Helper()
	email := "u-" + uuid.NewString()[:8] + "@example.com"
	cred := `{"email":"` + email + `","password":"correct-horse-42"}`
	if r := s.call("POST", "/v1/auth/signup", "", cred); r.status != 201 {
		s.t.Fatalf("signup: %d %s", r.status, r.body)
	}
	r := s.call("POST", "/v1/auth/login", "", cred)
	if r.status != 200 {
		s.t.Fatalf("login: %d %s", r.status, r.body)
	}
	var tok tokenJSON
	r.json(&tok)
	return tok.Token
}

func (s *stack) newAccount(token string) string {
	s.t.Helper()
	r := s.call("POST", "/v1/accounts", token, "")
	if r.status != 201 {
		s.t.Fatalf("create account: %d %s", r.status, r.body)
	}
	var a accountJSON
	r.json(&a)
	return a.ID.String()
}

func (s *stack) deposit(token, acct string, amount string) resp {
	s.t.Helper()
	return s.call("POST", "/v1/accounts/"+acct+"/deposit", token, `{"amount":`+amount+`}`, "Idempotency-Key", uuid.NewString())
}

// ---- TCP proxy to simulate the database going away ----

type proxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	up     bool
	conns  map[net.Conn]struct{}
}

func newProxy(t *testing.T, dbURL string) (*proxy, string) {
	t.Helper()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, target: u.Host, up: true, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close(); p.setUp(false) })
	u.Host = ln.Addr().String()
	return p, u.String()
}

func (p *proxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if !p.up {
			p.mu.Unlock()
			_ = c.Close()
			continue
		}
		p.mu.Unlock()
		backend, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		p.conns[c], p.conns[backend] = struct{}{}, struct{}{}
		p.mu.Unlock()
		go func() { _, _ = io.Copy(backend, c); _ = backend.Close() }()
		go func() { _, _ = io.Copy(c, backend); _ = c.Close() }()
	}
}

// setUp(false) severs every open connection and refuses new ones.
func (p *proxy) setUp(up bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.up = up
	if !up {
		for c := range p.conns {
			_ = c.Close()
		}
		p.conns = map[net.Conn]struct{}{}
	}
}
