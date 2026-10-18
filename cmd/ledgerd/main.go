// Command ledgerd runs the payments ledger HTTP API.
//
// Usage:
//
//	ledgerd                # migrate (unless MIGRATE_ON_START=false), then serve
//	ledgerd -migrate       # apply pending migrations and exit
//	ledgerd -reconcile     # recompute balances from ledger entries; exit 1 on mismatch
//	ledgerd -healthcheck   # GET /healthz on the local server; for Docker HEALTHCHECK
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/suhaan-24/ledgerd/internal/api"
	"github.com/suhaan-24/ledgerd/internal/auth"
	"github.com/suhaan-24/ledgerd/internal/config"
	"github.com/suhaan-24/ledgerd/internal/ledger"
	"github.com/suhaan-24/ledgerd/internal/outbox"
	"github.com/suhaan-24/ledgerd/internal/store"
	"github.com/suhaan-24/ledgerd/web"
)

func main() {
	// SIGTERM is what Kubernetes, Docker and Render send to stop a container;
	// SIGINT is Ctrl-C locally. Either one cancels ctx.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// After the first signal, restore default signal handling, so a second
	// Ctrl-C / SIGTERM kills the process instead of waiting for the drain.
	go func() {
		<-ctx.Done()
		stop()
	}()

	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "ledgerd: %v\n", err)
		os.Exit(1)
	}
}

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

// errReconcileFailed makes -reconcile exit non-zero when invariants fail.
var errReconcileFailed = errors.New("reconciliation found mismatches")

// run is main without the process-global side effects (os.Exit, real env,
// real stdout), so tests can call it directly.
func run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ledgerd", flag.ContinueOnError)
	migrateOnly := fs.Bool("migrate", false, "apply pending migrations and exit")
	reconcile := fs.Bool("reconcile", false, "recompute balances from ledger entries and exit")
	healthcheck := fs.Bool("healthcheck", false, "probe the local /healthz and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *healthcheck {
		return probe(ctx, getenv)
	}

	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	logger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	// Connect first (with retries), then migrate: if the database is still
	// booting, migrations would otherwise fail on the first attempt.
	pool, err := store.OpenPool(ctx, cfg.DatabaseURL, store.PoolOptions{
		MaxConns:         cfg.DBMaxConns,
		StatementTimeout: cfg.DBStatementTimeout,
		ConnectAttempts:  cfg.DBConnectAttempts,
		Logger:           logger,
	})
	if err != nil {
		logger.Error("startup failed", "err", err)
		return err
	}
	defer pool.Close()
	st := store.New(pool)

	if cfg.MigrateOnStart || *migrateOnly {
		start := time.Now()
		if err := store.Migrate(cfg.DatabaseURL); err != nil {
			logger.Error("startup failed", "err", err)
			return err
		}
		logger.Info("migrations applied", "took", time.Since(start).String())
	}
	if *migrateOnly {
		return nil
	}
	if *reconcile {
		report, err := st.Reconcile(ctx)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(stdout, report.String()); err != nil {
			return err
		}
		if !report.OK() {
			return errReconcileFailed
		}
		return nil
	}

	authSvc, err := auth.NewService(st, auth.Config{
		JWTSecret: cfg.JWTSecret, TokenTTL: cfg.JWTTTL, BcryptCost: cfg.BcryptCost,
	})
	if err != nil {
		return err
	}
	ledgerSvc := ledger.NewService(st, ledger.Config{
		MaxTransferPaise: cfg.MaxTransferPaise,
		MaxBalancePaise:  cfg.MaxBalancePaise,
		IdempotencyTTL:   cfg.IdempotencyTTL,
		MaxRetries:       3,
		CursorKey:        deriveKey(cfg.JWTSecret, "cursor"),

		MaxAccountsPerUser:     cfg.MaxAccountsPerUser,
		DailyDepositLimitPaise: cfg.DailyDepositLimitPaise,
		DepositsDisabled:       !cfg.DepositsEnabled,
	}, api.EncodeOutcome)

	var notifier outbox.Notifier = outbox.LogNotifier{Log: logger}
	if cfg.WebhookURL != "" {
		notifier = outbox.WebhookNotifier{URL: cfg.WebhookURL, Client: &http.Client{Timeout: 10 * time.Second}}
	}
	processor, err := outbox.NewProcessor(st, notifier, outbox.Config{
		Workers:       cfg.OutboxWorkers,
		BatchSize:     32,
		PollInterval:  cfg.OutboxPollInterval,
		Lease:         time.Minute,
		NotifyTimeout: 10 * time.Second,
		MarkTimeout:   5 * time.Second,
		MaxAttempts:   cfg.OutboxMaxAttempts,
		BaseBackoff:   time.Second,
		MaxBackoff:    5 * time.Minute,
	}, logger)
	if err != nil {
		return err
	}

	srv := api.New(api.Deps{
		Logger: logger, DB: st, Auth: authSvc, Ledger: ledgerSvc,
		MaxBodyBytes: cfg.MaxBodyBytes, RequestTimeout: cfg.RequestTimeout,
		RateLimitRPS: cfg.RateLimitRPS, RateLimitBurst: cfg.RateLimitBurst,
		AuthRateLimitRPS: cfg.AuthRateLimitRPS, AuthRateLimitBurst: cfg.AuthRateLimitBurst,
		TrustProxy: cfg.TrustProxy, UI: web.Handler(),
	})

	httpSrv := &http.Server{
		Addr:    cfg.HTTPAddr,
		Handler: srv.Handler(),
		// Timeouts on the server itself protect against slow clients
		// (Slowloris) holding connections open forever.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		// Request contexts are NOT cancelled by SIGTERM directly: Shutdown
		// below lets in-flight requests finish.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	// Listen before starting the goroutine so "port already in use" is
	// reported synchronously, and the log shows the real bound address.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		logger.Error("startup failed", "err", err)
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	}

	// Background workers get their own context so they can be stopped
	// AFTER the HTTP server has drained (in-flight transfers may still be
	// writing outbox rows until then).
	workerCtx, stopWorkers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWorkers()
	var workers sync.WaitGroup
	workers.Add(2)
	go func() { defer workers.Done(); processor.Run(workerCtx) }()
	go func() {
		defer workers.Done()
		st.RunIdempotencyJanitor(workerCtx, 10*time.Minute, func(err error) {
			logger.Warn("idempotency cleanup failed", "err", err)
		})
	}()

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", ln.Addr().String(), "version", version)
		serveErr <- httpSrv.Serve(ln)
	}()

	select {
	case err := <-serveErr:
		stopWorkers()
		workers.Wait()
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	// Graceful shutdown, in order:
	//  1. fail /readyz and wait SHUTDOWN_DELAY so load balancers stop routing here;
	//  2. stop accepting connections and drain in-flight requests;
	//  3. stop the outbox workers (each finishes its current delivery and
	//     releases events it claimed but had not started);
	//  4. close the DB pool (deferred above).
	logger.Info("shutdown signal received", "drain_timeout", cfg.ShutdownTimeout.String())
	srv.StartDraining()
	if cfg.ShutdownDelay > 0 {
		time.Sleep(cfg.ShutdownDelay)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	shutdownErr := httpSrv.Shutdown(shutdownCtx)
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		shutdownErr = errors.Join(shutdownErr, err)
	}
	stopWorkers()
	workers.Wait()
	if shutdownErr != nil {
		return fmt.Errorf("graceful shutdown: %w", shutdownErr)
	}
	logger.Info("shutdown complete")
	return nil
}

// probe implements -healthcheck: the distroless image has no curl, so the
// binary checks itself.
func probe(ctx context.Context, getenv func(string) string) error {
	port := getenv("PORT")
	if addr := getenv("HTTP_ADDR"); addr != "" {
		if _, p, err := net.SplitHostPort(addr); err == nil {
			port = p
		}
	}
	if port == "" {
		port = "8080"
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %d", resp.StatusCode)
	}
	return nil
}
