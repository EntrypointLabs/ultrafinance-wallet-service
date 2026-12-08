// Package main starts the wallet service. "migrate" logs in as MIGRATE_POSTGRES_USER, applies the wallet SQL files and
// seeds the chains and assets once, after the vendoring migrations; "verify-checkpoints" checks the ledger checkpoint
// chain against the S3 anchors. With no argument it refuses any login but a plain uf_app member, opens the uf_platform
// and uf_reconciler pools, starts every worker and serves until a stop signal.
// @title UltraFinance Wallet Service API
// @version 1.0
// @description Treasuries, customer allocations, movements, payouts and the ledger. API routes under /v1 take an API key, admin routes under /admin/v1 take a staff JWT and internal routes under /internal/v1 take a service JWT, all as "Bearer <token>" in the Authorization header. Amounts are strings of whole base units.
// @BasePath /
// @securityDefinitions.apikey APIKeyAuth
// @in header
// @name Authorization
// @description API key: "Bearer <key_id>.<secret>" for secret keys, "Bearer <key_id>" for publishable keys.
// @securityDefinitions.apikey StaffAuth
// @in header
// @name Authorization
// @description Platform staff JWT: "Bearer <token>", the Stytch staff project's session JWT in production.
// @securityDefinitions.apikey ServiceAuth
// @in header
// @name Authorization
// @description Service JWT: "Bearer <token>".
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/abuse"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/docs"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/migrations"
)

// migrateCommand is the argument that applies database migrations instead of serving requests.
const migrateCommand = "migrate"

// main loads settings, sets up logging, runs the chosen command and exits with an error code if it fails.
func main() {
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	load := config.Load
	switch command {
	case migrateCommand:
		load = config.LoadDatabase
	case verifyCommand:
		load = config.LoadVerifier
	}
	cfg, err := load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log, err := logger.New(logger.Config{
		Level:   cfg.Server.LogLevel,
		Format:  cfg.Server.LogFormat,
		Service: cfg.Server.ServiceName,
		Version: cfg.Server.ServiceVersion,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, fmt.Errorf("logger: %w", err))
		os.Exit(1)
	}
	zap.ReplaceGlobals(log)
	err = run(cfg, log, command)
	if err != nil {
		log.Error("wallet service stopped", zap.Error(err))
	}
	if syncErr := log.Sync(); syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.ENOTTY) {
		fmt.Fprintln(os.Stderr, fmt.Errorf("logger sync: %w", syncErr))
	}
	if err != nil {
		os.Exit(1)
	}
}

// run connects to the database and then either migrates and seeds or serves the HTTP API.
func run(cfg config.Config, log *zap.Logger, command string) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var opts []postgres.Option
	if cfg.Postgres.LogSQL {
		opts = append(opts, postgres.WithQueryLogger(log))
	}
	if command == verifyCommand {
		return verifyCheckpoints(ctx, cfg, opts, log)
	}
	login := cfg.Postgres
	if command == migrateCommand {
		login = cfg.Postgres.As(cfg.Migrate.User, cfg.Migrate.Password)
	}
	db, err := postgres.New(ctx, login.Kit(cfg.Server.ServiceName), opts...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("postgres: close: %w", closeErr))
		}
	}()
	if command == migrateCommand {
		group, err := migrations.Apply(ctx, db.DB, cfg.Deployment.Network)
		if err != nil {
			return fmt.Errorf("migrations: %w", err)
		}
		log.Info("migrations applied and chains seeded", zap.Stringer("group", group), zap.String("network", cfg.Deployment.Network))
		return nil
	}
	return serve(ctx, cfg, db, opts, log)
}

// serve opens the role pools and outside clients, starts every worker, builds the guards and every module, serves
// requests, and on a stop signal stops taking requests and waits for the workers to finish their round.
func serve(ctx context.Context, cfg config.Config, db *postgres.DB, opts []postgres.Option, log *zap.Logger) (err error) {
	if err := checkRuntimeRole(ctx, db.DB); err != nil {
		return err
	}
	roles, err := openRolePools(ctx, cfg, db, opts)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, roles.close()) }()
	c, err := newClients(ctx, cfg, db, log)
	if err != nil {
		return err
	}
	defer c.close()
	a, err := build(ctx, cfg, log, roles, c)
	if err != nil {
		return err
	}

	fetcher, err := auth.NewJWKSFetcher(cfg.Auth.Issuers()...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := fetcher.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("auth: closing jwks fetcher: %w", closeErr))
		}
	}()
	if err := fetcher.FetchOnStartup(ctx); err != nil {
		return err
	}
	if pending := fetcher.Pending(); len(pending) > 0 {
		log.Warn("service signing keys not reachable yet; they load on first use", zap.Strings("jwks", pending))
	}
	upstreams := fetcher.Upstreams()
	upstreams["privy"] = cfg.Privy.BaseURL
	upstreams["base rpc"] = cfg.Chains.BaseRPCURL
	upstreams["hyperevm rpc"] = cfg.Chains.HyperEVMRPCURL
	upstreams["solana rpc"] = cfg.Chains.Solana.RPCURL
	upstreams["cctp iris"] = cfg.CCTP.IrisURL
	upstreams["hyperliquid"] = cfg.Hyperliquid.APIURL
	if cfg.Vendoring.Enabled() {
		upstreams["vendoring"] = cfg.Vendoring.URL
	}
	go pqtls.Report(ctx, log, upstreams)
	verifier := auth.NewVerifier(fetcher, auth.WithClockSkew(cfg.Auth.ClockSkew), auth.WithLogger(log))

	gin.SetMode(cfg.Server.GinMode)
	engine, err := httpapi.NewEngine(log, httpapi.EngineConfig{
		TrustedProxies: cfg.Server.TrustedProxies,
		GzipThreshold:  cfg.Server.GzipThreshold,
		CORS:           middleware.CORSConfig{},
	})
	if err != nil {
		return err
	}
	shield := abuse.New(abuse.Config{Settings: cfg.Abuse, DB: db.DB, Log: log, Failures: c.limits, Rates: c.limits})
	guards := httpapi.Guards{
		APIKey:  keyGuards(apikey.Guard(db.DB, cfg.Server.APIKeyLastUsed, shield.Denied)),
		Staff:   gin.HandlersChain{auth.RequireUserJWT(verifier, cfg.Auth.Audience)},
		Service: gin.HandlersChain{auth.RequireServiceJWT(verifier, cfg.Auth.Audience, httpapi.ScopeInternalRead)},
	}
	var draining atomic.Bool
	deps := httpapi.Deps{DB: db, Log: log, Cfg: cfg, Errors: httpapi.NewErrorMapper(), Draining: &draining, Rates: c.limits, Shield: shield}
	if c.tokens != nil {
		deps.JWKS = c.tokens.JWKSHandler()
	}
	httpapi.Register(engine, deps, guards, docs.SwaggerInfo.ReadDoc(), a.modules()...)
	a.mountWebhooks(engine)

	workCtx, stopWork := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stopWork()
		if !waitFor(&workers, cfg.Server.ShutdownTimeout) {
			log.Warn("workers still running at shutdown timeout; open intents are resolved on the next start")
		}
	}()
	if err := a.startWorkers(workCtx, &workers); err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.Server.HTTPAddr,
		Handler:           engine,
		ReadTimeout:       cfg.Server.ReadTimeout,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		WriteTimeout:      cfg.Server.HTTPWriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		MaxHeaderBytes:    cfg.Server.MaxHeaderBytes,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("wallet service listening", zap.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down: readiness now fails, no new worker rounds start")
	draining.Store(true)
	stopWork()
	time.Sleep(cfg.Server.DrainDelay)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// waitFor waits for wg up to d and reports whether everything finished in time.
func waitFor(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}
