// Package api is the HTTP layer: routing, request decoding, response
// encoding and middleware. Handlers stay thin: they translate HTTP to Go
// calls and Go errors back to HTTP. Business rules live in internal/ledger.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/auth"
	"github.com/suhaan-24/ledgerd/internal/ledger"
)

// Pinger is the slice of the store that the readiness check needs. Depending
// on this one-method interface instead of *store.Store lets unit tests pass a
// fake that fails on demand.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Authenticator verifies credentials and tokens (implemented by auth.Service).
type Authenticator interface {
	Signup(ctx context.Context, email, password string) (auth.User, error)
	Login(ctx context.Context, email, password string) (auth.Token, error)
	Authenticate(ctx context.Context, token string) (uuid.UUID, error)
}

// Deps are the collaborators and settings the HTTP layer needs.
type Deps struct {
	Logger         *slog.Logger
	DB             Pinger
	Auth           Authenticator
	Ledger         *ledger.Service
	MaxBodyBytes   int64
	RequestTimeout time.Duration
	RateLimitRPS   float64 // per authenticated user
	RateLimitBurst int
	// Signup and login get their own, much tighter per-IP bucket: they are
	// unauthenticated and each one costs a bcrypt hash.
	AuthRateLimitRPS   float64
	AuthRateLimitBurst int
	TrustProxy         bool
	// UI, if non-nil, is served at GET / (the optional demo page).
	UI http.Handler
}

// Server holds the dependencies shared by all handlers.
type Server struct {
	log            *slog.Logger
	db             Pinger
	auth           Authenticator
	ledger         *ledger.Service
	mux            *http.ServeMux
	limiter        *rateLimiter // per user
	authLimiter    *rateLimiter // per IP, signup + login
	emailLimiter   *rateLimiter // per target email, login
	maxBodyBytes   int64
	requestTimeout time.Duration
	trustProxy     bool
	draining       atomic.Bool

	// apiRoutes records every pattern registered through handle, so a test
	// can compare the router against api/openapi.yaml.
	apiRoutes []string
}

// New builds a Server and registers every route. Zero-valued limits fall
// back to the same defaults as internal/config.
func New(d Deps) *Server {
	if d.RateLimitRPS <= 0 {
		d.RateLimitRPS = 10
	}
	if d.RateLimitBurst <= 0 {
		d.RateLimitBurst = 20
	}
	if d.AuthRateLimitRPS <= 0 {
		d.AuthRateLimitRPS = 1
	}
	if d.AuthRateLimitBurst <= 0 {
		d.AuthRateLimitBurst = 10
	}
	if d.MaxBodyBytes <= 0 {
		d.MaxBodyBytes = 64 << 10
	}
	if d.RequestTimeout <= 0 {
		d.RequestTimeout = 10 * time.Second
	}
	s := &Server{
		log: d.Logger, db: d.DB, auth: d.Auth, ledger: d.Ledger, mux: http.NewServeMux(),
		limiter:     newRateLimiter(d.RateLimitRPS, d.RateLimitBurst),
		authLimiter: newRateLimiter(d.AuthRateLimitRPS, d.AuthRateLimitBurst),
		// 10 login attempts per email per 15 minutes, however many IPs they
		// come from: a botnet rotating IPs still gets ~1,000 guesses a day
		// at one account instead of millions. The cost: an attacker can
		// lock a victim out of logging in for up to 15 minutes.
		emailLimiter:   newRateLimiter(loginAttemptsPerEmail/loginEmailWindow.Seconds(), loginAttemptsPerEmail),
		maxBodyBytes:   d.MaxBodyBytes,
		requestTimeout: d.RequestTimeout,
		trustProxy:     d.TrustProxy,
	}
	s.routes(d.UI)
	return s
}

// Handler returns the root http.Handler with the middleware stack applied.
func (s *Server) Handler() http.Handler {
	var h http.Handler = s.mux
	h = s.timeout(h)
	h = s.limitBody(h)
	h = s.recoverPanics(h)
	h = s.logRequests(h)
	h = requestID(h)
	h = securityHeaders(h)
	return h
}

const (
	loginAttemptsPerEmail = 10
	loginEmailWindow      = 15 * time.Minute
)

// StartDraining makes /readyz fail so load balancers stop sending new
// requests while in-flight ones finish.
func (s *Server) StartDraining() { s.draining.Store(true) }

// APIRoutes returns the documented API patterns, e.g. "GET /healthz".
func (s *Server) APIRoutes() []string { return slices.Clone(s.apiRoutes) }

func (s *Server) routes(ui http.Handler) {
	// Go 1.22 patterns: "METHOD /path/{wildcard}". The mux does method
	// matching and path parameters, so no third-party router is needed.
	//
	// Every API endpoint MUST be registered with s.handle. That is what
	// TestRoutesMatchOpenAPISpec checks against api/openapi.yaml.
	s.handle("GET /healthz", s.handleHealthz)
	s.handle("GET /readyz", s.handleReadyz)

	s.handle("POST /v1/auth/signup", s.handleSignup)
	s.handle("POST /v1/auth/login", s.handleLogin)

	s.handle("POST /v1/accounts", s.requireAuth(s.handleCreateAccount))
	s.handle("GET /v1/accounts", s.requireAuth(s.handleListAccounts))
	s.handle("GET /v1/accounts/{id}", s.requireAuth(s.handleGetAccount))
	s.handle("POST /v1/accounts/{id}/deposit", s.requireAuth(s.handleDeposit))
	s.handle("GET /v1/accounts/{id}/entries", s.requireAuth(s.handleListEntries))

	s.handle("POST /v1/transfers", s.requireAuth(s.handleCreateTransfer))
	s.handle("GET /v1/transfers/{id}", s.requireAuth(s.handleGetTransfer))

	// Not part of the API contract, so registered directly on the mux.
	s.docsRoutes()
	if ui != nil {
		s.mux.Handle("GET /{$}", ui)
		s.mux.Handle("GET /app.js", ui)
	}
	// Catch-all so unknown routes get the JSON error envelope instead of the
	// standard library's plain-text "404 page not found".
	s.mux.HandleFunc("/", s.handleNoRoute)
}

// handle registers an API route and records it for the spec check.
func (s *Server) handle(pattern string, h http.HandlerFunc) {
	s.apiRoutes = append(s.apiRoutes, pattern)
	s.mux.HandleFunc(pattern, h)
}

// handleNoRoute answers 405 when the path exists under a different method
// and 404 otherwise.
//
// Because "/" matches every method, a request like POST /healthz lands here
// instead of the mux's own 405 logic, so we recompute it: ask the mux which
// pattern each other method would hit, and if any is not this catch-all, the
// path exists and the method is what's wrong.
func (s *Server) handleNoRoute(w http.ResponseWriter, r *http.Request) {
	var allowed []string
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if m == r.Method {
			continue
		}
		probe := r.Clone(r.Context())
		probe.Method = m
		if _, pattern := s.mux.Handler(probe); pattern != "/" && pattern != "" {
			allowed = append(allowed, m)
		}
	}
	if len(allowed) > 0 {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method "+r.Method+" is not allowed on this path")
		return
	}
	writeError(w, http.StatusNotFound, "not_found", "no route for "+r.Method+" "+r.URL.Path)
}
