// Builds everything serve runs: the three connection pools (uf_app for the API and most workers, uf_platform
// for platform setup and staff postings, uf_reconciler for reconciliation and checkpoints), the outside clients,
// the HTTP modules and the background workers. Every worker runs on every replica; each one claims its work with
// row locks, SKIP LOCKED, advisory locks or ledger keys, so replicas never do the same work twice.

package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/counter"
	"github.com/EntrypointLabs/ultrafinance-kit/email"
	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	kitredis "github.com/EntrypointLabs/ultrafinance-kit/redis"
	"github.com/EntrypointLabs/ultrafinance-kit/worker"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/alert"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/allocation"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/builderfee"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/chainreader"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/copytrade"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/eventsample"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fiat"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/float"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/gas"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/housekeeping"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/intentcheck"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/openinterest"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/payout"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/platformsetup"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/referral"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reserve"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/staffledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/tradepolicy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/vendoring"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the fixed settings of the outside clients that have no setting of their own.
const (
	usdcDecimals     = 6
	solanaCheckWait  = 2 * time.Second
	hlCooldown       = 30 * time.Second
	hlAttemptTimeout = 10 * time.Second
	fiatWebhookPath  = "/webhooks/fiat/:provider"
	vendoringRead    = "vendoring:read"
)

// pools holds the service's three connection pools, one per database role.
type pools struct {
	app      *postgres.DB
	platform *postgres.DB
	recon    *postgres.DB
}

// errUnsafeRuntimeRole is returned when the server's login could bypass the database's money rules.
var errUnsafeRuntimeRole = errors.New("POSTGRES_USER must be a uf_app member that is not a superuser, owns no table and is not in ledger_owner or uf_platform")

// checkRuntimeRole refuses a server login that is a superuser, owns a public table, is in ledger_owner or uf_platform, or is not in uf_app.
func checkRuntimeRole(ctx context.Context, db bun.IDB) error {
	var unsafe bool
	err := db.QueryRowContext(ctx, `
		select r.rolsuper
		    or not pg_has_role(current_user, 'uf_app', 'member')
		    or pg_has_role(current_user, 'ledger_owner', 'member')
		    or pg_has_role(current_user, 'uf_platform', 'member')
		    or exists (
		         select 1 from pg_class c join pg_namespace n on n.oid = c.relnamespace
		          where n.nspname = 'public' and c.relkind in ('r', 'p') and pg_has_role(current_user, c.relowner, 'usage'))
		  from pg_roles r
		 where r.rolname = current_user`).Scan(&unsafe)
	if err != nil {
		return fmt.Errorf("check runtime role: %w", err)
	}
	if unsafe {
		return errUnsafeRuntimeRole
	}
	return nil
}

// openRolePools opens the uf_platform and uf_reconciler pools next to the app pool.
func openRolePools(ctx context.Context, cfg config.Config, app *postgres.DB, opts []postgres.Option) (pools, error) {
	p := pools{app: app}
	var err error
	platform := cfg.Postgres.As(cfg.Roles.PlatformUser, cfg.Roles.PlatformPassword)
	if p.platform, err = postgres.New(ctx, platform.Kit(cfg.Server.ServiceName+"-platform"), opts...); err != nil {
		return p, fmt.Errorf("postgres: platform pool: %w", err)
	}
	recon := cfg.Postgres.As(cfg.Roles.ReconcilerUser, cfg.Roles.ReconcilerPassword)
	if p.recon, err = postgres.New(ctx, recon.Kit(cfg.Server.ServiceName+"-reconciler"), opts...); err != nil {
		return p, errors.Join(fmt.Errorf("postgres: reconciler pool: %w", err), p.platform.Close())
	}
	return p, nil
}

// close closes the two role pools; the app pool is closed by run.
func (p pools) close() error {
	return errors.Join(p.platform.Close(), p.recon.Close())
}

// clients holds every outside client and the one Privy signer every signing path goes through.
type clients struct {
	privy     *privy.Client
	evm       map[string]*evm.Client
	solana    *solana.Client
	hl        *hyperliquid.Client
	iris      *cctp.Client
	signer    *signing.AddressSigner
	cctp      cctp.Addresses
	redis     *kitredis.Client
	limits    *counter.Store
	tokens    *auth.Signer
	vendoring *vendoring.Client
}

// newClients builds the outside clients; no network call is made until a worker or request uses one.
func newClients(ctx context.Context, cfg config.Config, app *postgres.DB, log *zap.Logger) (clients, error) {
	var keys []privy.Signer
	if cfg.Privy.AuthorizationKey != "" {
		key, err := privy.ParseAuthorizationKey(cfg.Privy.AuthorizationKey)
		if err != nil {
			return clients{}, err
		}
		keys = append(keys, key)
	}
	p, err := privy.New(privy.Config{AppID: cfg.Privy.AppID, AppSecret: cfg.Privy.AppSecret, BaseURL: cfg.Privy.BaseURL, AuthorizationKeys: keys})
	if err != nil {
		return clients{}, err
	}
	addrs, ok := cctp.AddressesFor(cctp.Network(cfg.Deployment.Network))
	if !ok {
		return clients{}, fmt.Errorf("no CCTP addresses for network %s", cfg.Deployment.Network)
	}
	c := clients{privy: p, evm: map[string]*evm.Client{}, cctp: addrs, signer: signing.NewAddressSigner(app.DB, p).WithTills(signing.TillRules{Addrs: addrs, AllowSolanaBurns: cfg.Privy.SolanaTillCCTPBurns, SolanaCustomerFloat: cfg.Chains.CustomerSOLFloat}).WithBuilderCap(cfg.Trading.BuilderMaxFee)}
	rpcs := map[string]string{seed.ChainBase: cfg.Chains.BaseRPCURL, seed.ChainHyperEVM: cfg.Chains.HyperEVMRPCURL}
	for chainID, url := range rpcs {
		if url == "" {
			continue
		}
		if c.evm[chainID], err = evm.Dial(ctx, url, cfg.Chains.RPCTimeout); err != nil {
			return clients{}, fmt.Errorf("%s rpc: %w", chainID, err)
		}
	}
	if c.tokens, c.vendoring, err = vendoringClient(cfg); err != nil {
		return clients{}, err
	}
	c.solana = solana.New(cfg.Chains.Solana)
	c.signer.WithSolanaTokens(c.solana)
	c.iris = cctp.NewClient(cfg.CCTP.IrisURL, "", pqtls.Client(cfg.Hyperliquid.Timeout))
	h := venue.HTTP{Base: pqtls.Transport(), Timeout: cfg.Hyperliquid.Timeout, Cooldown: hlCooldown, AttemptTimeout: hlAttemptTimeout}
	if c.hl, err = hyperliquid.New(cfg.Hyperliquid.Kit(), h, c.signer, log); err != nil {
		return clients{}, fmt.Errorf("hyperliquid: %w", err)
	}
	for _, warning := range cfg.Redis.Warnings {
		log.Warn(warning)
	}
	if !cfg.Redis.Enabled() {
		log.Warn("REDIS_BUSINESS_ADDRS not set: rate limits, trade signing rates included, and failed sign-in lockouts are counted in Postgres alone")
		c.limits = counter.New(nil, app.DB, cfg.Server.ServiceName+":", log)
		return c, nil
	}
	c.redis, err = kitredis.New(ctx, kitredis.Config{
		Addrs: cfg.Redis.Addrs, Username: cfg.Redis.Username, Password: cfg.Redis.Password,
		DB: cfg.Redis.DB, TLS: cfg.Redis.TLS, Namespace: cfg.Server.ServiceName,
	})
	if err != nil {
		c.close()
		return clients{}, fmt.Errorf("redis: %w", err)
	}
	c.limits = counter.New(c.redis.Raw(), app.DB, cfg.Server.ServiceName+":", log)
	return c, nil
}

// vendoringClient returns this service's token signer when AUTH_SIGNING_KEY is set, and the vendoring client when VENDORING_URL is too.
func vendoringClient(cfg config.Config) (*auth.Signer, *vendoring.Client, error) {
	if cfg.Auth.SigningKey == "" {
		return nil, nil, nil
	}
	tokens, err := auth.NewSigner(cfg.Server.ServiceName, cfg.Auth.SigningKey, cfg.Auth.SigningKeyID)
	if err != nil {
		return nil, nil, fmt.Errorf("auth signing key: %w", err)
	}
	if !cfg.Vendoring.Enabled() {
		return tokens, nil, nil
	}
	h := &http.Client{Timeout: cfg.Vendoring.Timeout, Transport: auth.Transport(tokens, cfg.Vendoring.Audience, nil, vendoringRead)}
	return tokens, vendoring.New(cfg.Vendoring.URL, h, cfg.Vendoring.CacheTTL), nil
}

// close closes the EVM and Redis connections.
func (c clients) close() {
	for _, e := range c.evm {
		e.Close()
	}
	if c.redis != nil {
		_ = c.redis.Close()
	}
}

// app holds the services the HTTP modules and the workers share.
type app struct {
	cfg        config.Config
	log        *zap.Logger
	db         pools
	c          clients
	gate       *signing.Gate
	evmIDs     map[string]*big.Int
	alerts     *alert.Staff
	fees       *fees.Service
	limits     *float.ChainLimits
	policies   *tradepolicy.Reader
	provision  *provisioning.Service
	allocation *allocation.Service
	mover      movement.Mover
	payouts    *payout.Service
	fiat       *fiat.Service
	reconciler *reconcile.Reconciler
	setup      *platformsetup.Service
	reserve    *reserve.Service
	anchor     housekeeping.WriteOnceStore
}

// build wires every service from the pools and clients.
func build(ctx context.Context, cfg config.Config, log *zap.Logger, db pools, c clients) (*app, error) {
	backoff.SetMaxWait(cfg.Chains.WorkBackoffMax)
	alerts, err := staffAlerts(cfg, log)
	if err != nil {
		return nil, err
	}
	ids, err := evmChainIDs(ctx, db.app, c)
	if err != nil {
		return nil, err
	}
	if err := checkBuilder(ctx, db, log); err != nil {
		return nil, err
	}
	a := &app{cfg: cfg, log: log, db: db, c: c, gate: signing.NewGate(nil).RecordTo(signing.NewRecorder(db.app.DB)), evmIDs: ids, alerts: alerts}
	if a.anchor, err = anchorStore(ctx, cfg.Anchor, log); err != nil {
		return nil, err
	}
	safeReaders := map[string]*safe.Reader{}
	approveRPCs := map[string]signing.ApproveRPC{}
	setupChains := map[string]platformsetup.EVMChain{}
	for chainID, client := range c.evm {
		approveRPCs[chainID], setupChains[chainID] = client, client
		if d, err := safe.DeploymentFor(ids[chainID]); err == nil {
			safeReaders[chainID] = safe.NewReader(client, d)
		}
	}
	a.fees = feeService(cfg, db, c, alerts, log)
	a.policies = tradepolicy.New(db.app.DB, cfg.Trading.PolicyTTL)
	a.limits = float.NewChainLimits(db.app.DB, safeReaders, c.solana)
	a.provision = provisioning.NewService(db.app.DB, c.privy, provisioning.NewPrivyTillAllowlist(c.privy, cfg.Privy.TillConditionSetID), provisioning.Options{
		CustomerWalletPolicyID: cfg.Privy.CustomerPolicyID, CustomerSolanaWalletPolicyID: cfg.Privy.CustomerSolanaPolicy,
		DepositPolicyIDs: cfg.Privy.DepositPolicyIDs, DepositChains: cfg.Privy.DepositChains,
	}).WithSolanaTill(provisioning.NewPrivySolanaTillAllowlist(c.privy, cfg.Privy.TillPayoutSetIDs[seed.ChainSolana])).WithPolicies(a.policies)
	a.mover = movement.NewHyperliquidMover(c.hl)
	a.allocation = allocation.NewService(db.app.DB, a.provision, a.mover, allocation.Options{
		HyperCoreChain: seed.ChainHyperCore, SolanaChain: seed.ChainSolana, Solana: a.provision, SolanaTokens: c.solana,
	})
	a.reserve = reserve.New(db.app.DB, db.platform.DB, reserveChains(c, ids, safeReaders, []byte(cfg.Secrets.SquadsCreateKey)), a.gate, nil, log)
	a.payouts = payout.NewService(db.app.DB, log, map[string]fiat.Provider{}, a.reserve, a.limits, a.fees)
	a.reserve.SetCompleter(a.payouts)
	a.reserve.SetAlerter(a.alerts)
	a.fiat = fiat.NewService(db.app.DB, a.payouts)
	a.reconciler = reconcile.New(db.recon.DB, db.platform, balanceReaders(c, cfg.Trading.PhoenixAPIURL), alerts, log)
	approver := signing.NewCCTPApprover(approveRPCs, c.signer, c.cctp.TokenMessengerV2)
	a.setup = platformsetup.New(db.platform.DB,
		platformsetup.Config{
			Network: cfg.Deployment.Network, SquadsSecret: []byte(cfg.Secrets.SquadsCreateKey), Approver: approver,
			SolanaTillCCTPBurns: cfg.Privy.SolanaTillCCTPBurns, SolanaCustomerFloat: cfg.Chains.CustomerSOLFloat,
		},
		c.privy, platformIntents{db: db.platform.DB}, setupChains, c.solana)
	return a, nil
}

// feeService builds the fee holder: gas priced over each chain's RPC, Circle's fee from Iris, and shortfalls reported to staff.
func feeService(cfg config.Config, db pools, c clients, alerts *alert.Staff, log *zap.Logger) *fees.Service {
	rpcs := map[string]fees.EVMFees{}
	for chainID, client := range c.evm {
		rpcs[chainID] = client
	}
	est := fees.DefaultEstimatorConfig()
	est.MarginBps = cfg.Prices.FeeMarginBps
	return fees.NewService(alerts, fees.NewEstimator(db.app.DB, fees.NoPrices{}, rpcs, c.iris, est), log)
}

// reserveChains gathers what the reserve proposer reads: receipts, heads and Safe nonces per EVM chain, and the Solana client.
func reserveChains(c clients, ids map[string]*big.Int, safes map[string]*safe.Reader, squadsSecret []byte) reserve.Chains {
	chains := reserve.Chains{
		EVM: map[string]reserve.EVMChain{}, Safes: map[string]reserve.SafeNonces{}, EVMIDs: ids,
		Solana: c.solana, MultisigOf: reserve.MultisigOf(transit.SquadsMultisig(squadsSecret)),
	}
	for chainID, client := range c.evm {
		chains.EVM[chainID] = client
	}
	for chainID, reader := range safes {
		chains.Safes[chainID] = reader
	}
	return chains
}

// returnPoster builds the staff ledger service that posts completed unattributed returns on the uf_platform connection.
func (a *app) returnPoster() *staffledger.Service {
	return staffledger.NewService(a.db.platform, a.db.recon, a.reconciler, transit.NewReturns(a.db.app.DB))
}

// staffAlerts builds the staff alerter, with email when a staff address is set.
func staffAlerts(cfg config.Config, log *zap.Logger) (*alert.Staff, error) {
	if cfg.Staff.AlertEmail == "" {
		return alert.NewStaff(log, nil, ""), nil
	}
	sender, err := cfg.Staff.Email.Sender()
	if err != nil {
		return nil, err
	}
	mailCfg := cfg.Staff.Email.Config()
	mailCfg.Specs = map[string]email.Spec{alert.EmailName: alert.Spec}
	mailer, err := email.NewMailer(sender, mailCfg)
	if err != nil {
		return nil, err
	}
	return alert.NewStaff(log, mailer, cfg.Staff.AlertEmail), nil
}

// evmChainIDs reads the seeded EVM chain id of every chain an RPC is configured for.
func evmChainIDs(ctx context.Context, db *postgres.DB, c clients) (map[string]*big.Int, error) {
	var chains []model.Chain
	if err := db.NewSelect().Model(&chains).Where("family = 'evm'").Where("evm_chain_id is not null").Scan(ctx); err != nil {
		return nil, fmt.Errorf("read chains: %w", err)
	}
	ids := map[string]*big.Int{}
	for _, ch := range chains {
		ids[ch.ID] = big.NewInt(*ch.EVMChainID)
	}
	for chainID := range c.evm {
		if ids[chainID] == nil {
			return nil, fmt.Errorf("chain %s is not seeded; run migrate first", chainID)
		}
	}
	return ids, nil
}

// checkBuilder warns at startup when a business charges a trading fee but no builder wallet is active; those businesses' Hyperliquid orders are refused until one is.
func checkBuilder(ctx context.Context, db pools, log *zap.Logger) error {
	err := signing.CheckBuilderReady(ctx, db.app.DB, time.Now())
	if err == nil || !errors.Is(err, signing.ErrBuilderMissing) {
		return err
	}
	log.Warn("trading fees are set but no builder wallet is active; those businesses' Hyperliquid orders are refused until one is", zap.Error(err))
	return nil
}

// balanceReaders returns a balance reader for each EVM chain by chain id, for Solana and HyperCore by family, and for Phoenix collateral by venue, read from Phoenix's API at phoenixURL.
func balanceReaders(c clients, phoenixURL string) map[string]reconcile.BalanceReader {
	readers := map[string]reconcile.BalanceReader{
		reconcile.FamilySolana:    reconcile.SolanaReader{Chain: c.solana, FindATA: solana.FindATA},
		reconcile.FamilyHyperCore: reconcile.HyperCoreReader{Venue: c.hl, Rewards: c.hl},
		provisioning.VenuePhoenix: reconcile.PhoenixReader{Venue: settlement.PhoenixAPI{Base: phoenixURL}},
	}
	for chainID, client := range c.evm {
		readers[chainID] = reconcile.EVMReader{Chain: client}
	}
	return readers
}

// modules returns every HTTP module, each with the caller functions and guards it needs.
func (a *app) modules() []httpapi.Module {
	idem := a.idempotent()
	limits := a.tradeLimits()
	return []httpapi.Module{
		provisioning.Module(a.provision, provisioningCaller, idem),
		deposit.Module(appID),
		eventsample.Module,
		allocation.Module(a.allocation, movementCaller, idem),
		referral.Module(referral.NewService(a.db.app.DB), movementCaller, idem),
		copytrade.Module(idem),
		builderfee.Module(builderfee.NewSweeper(a.db.app.DB, a.mover)),
		movement.Module(movementCaller),
		payout.Module(a.payouts, payoutCaller, idem),
		platformsetup.Module(a.setup),
		reserve.Module(a.reserve),
		settlement.Module(),
		signing.RecordModule(appID),
		signing.TradeModule(signing.NewTradeSigner(a.db.app.DB, a.c.privy, a.c.hl, limits, nil)),
		signing.SolanaModule(signing.NewSolanaTradeSigner(a.db.app.DB, a.c.privy, limits, a.solanaVenues(), nil)),
		staffledger.Module(staffledger.Config{
			Platform: a.db.platform, Recon: a.db.recon, Runner: a.reconciler, Returns: transit.NewReturns(a.db.app.DB),
			AppOf: appID, StaffOf: staffledger.StaffFromRequest,
		}),
	}
}

// tradeLimits returns the business trading rules every customer trade is checked against before it is signed.
func (a *app) tradeLimits() *signing.TradeLimits {
	t := a.cfg.Trading
	maxOrder, _ := decimal.NewFromString(t.MaxOrderUSDC)
	maxDaily, _ := decimal.NewFromString(t.MaxDailyTurnoverUSDC)
	cfg := signing.TradeLimitsConfig{
		PriceBandBps: t.PriceBandBps, SignRPS: t.SignRPS, SignBurst: t.SignBurst, MarketTTL: t.MarketTTL,
		MaxOrderUSDC: maxOrder, MaxDailyTurnoverUSDC: maxDaily,
	}
	limits := signing.NewTradeLimits(a.db.app.DB, a.c.hl, a.c.limits, cfg).WithPolicies(a.policies)
	if a.c.vendoring != nil {
		limits.WithPredictionVenues(a.c.vendoring)
	}
	return limits
}

// solanaVenues returns the programs each Solana venue's customer transactions may call, the compute unit price cap, Phoenix's onboarder and the venues' own co-signers.
func (a *app) solanaVenues() signing.SolanaVenues {
	programs, _ := a.cfg.Trading.SolanaPrograms()
	coSigners, _ := a.cfg.Trading.SolanaCoSigners()
	return signing.SolanaVenues{Programs: programs, MaxComputeUnitPrice: a.cfg.Trading.MaxComputeUnitPrice, Onboarder: a.cfg.Trading.Onboarder(), CoSigners: coSigners}
}

// idempotent returns the retry-key check for API key and internal service writes, keeping each caller's stored answers apart.
func (a *app) idempotent() gin.HandlerFunc {
	return middleware.Idempotency(a.cfg.Server.IdempotencyTTL,
		middleware.WithIdempotencyStore(idempotency.New(a.db.app.DB, a.cfg.Server.IdempotencyLock, []byte(a.cfg.Secrets.IdempotencyKey),
			retryCaller, idempotency.WithNamespace("wallet"))),
		middleware.WithKeyScope(keyScope))
}

// mountWebhooks adds the public fiat provider webhook; with no provider registered it answers 404.
func (a *app) mountWebhooks(r gin.IRouter) {
	r.POST(fiatWebhookPath, httpapi.BodyLimit(a.cfg.Server.MaxBodyBytes), a.fiat.Webhook(a.log))
}

// startWorkers starts every background worker and returns once they are all running; wg ends when ctx does.
func (a *app) startWorkers(ctx context.Context, wg *sync.WaitGroup) error {
	jobs, err := a.workers(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		l := worker.Loop{
			Name: j.name, Every: j.every, MaxBackoff: a.cfg.Chains.WorkerMaxBackoff, AlertAfter: a.cfg.Chains.WorkerAlertAfter,
			Grace: a.cfg.Server.ShutdownTimeout / 2,
			Log:   a.log, Alert: a.alerts.WorkerFailing,
		}
		wg.Go(func() { l.Run(ctx, j.run) })
	}
	a.log.Info("workers started", zap.Int("count", len(jobs)))
	return nil
}

// job is one background worker: its name, how often it runs and one round of its work.
type job struct {
	name  string
	every time.Duration
	run   func(context.Context) error
}

// workers lists every background worker this replica runs.
func (a *app) workers(ctx context.Context) ([]job, error) {
	every := a.cfg.Chains.WorkerEvery
	executor, err := a.executor()
	if err != nil {
		return nil, err
	}
	readers, err := a.chainReaders(ctx)
	if err != nil {
		return nil, err
	}
	snap, checkpoints := housekeeping.NewSnapshotter(a.db.recon), housekeeping.NewCheckpointer(a.db.recon, a.anchor)
	unanchored := housekeepingErrors(a.log)
	gasWorker := gas.NewWorker(gas.NewRecorder(a.db.app.DB, fees.NoPrices{}, a.fees, usdcDecimals), a.log)
	feeReleaser := fees.NewReleaser(a.db.app.DB, a.log).WithAlerter(a.alerts)
	allowlist := payout.NewAllowlist(a.db.app.DB, a.c.privy, a.cfg.Privy.TillPayoutSetIDs, a.log)
	floatWorker := float.New(a.db.app.DB, a.limits, a.alerts, a.log)
	settlementWorker := settlement.New(a.db.app.DB, a.c.hl, seed.ChainHyperCore, a.log).WithAlerter(a.alerts).
		WithSolana(settlement.ChainHistory{Chain: a.c.solana}, seed.ChainSolana, a.solanaVenues().Programs[provisioning.VenueWorld], a.solanaVenues().Programs[provisioning.VenueJupiterPM]).
		WithPhoenix(settlement.PhoenixAPI{Base: a.cfg.Trading.PhoenixAPIURL}, seed.ChainSolana)
	if a.cfg.Trading.JupiterAPIKey == "" {
		a.log.Warn("jupiter_pm settlement is off: JUPITER_API_KEY is not set, so prediction market orders are not booked")
	} else {
		settlementWorker.WithPredictions(settlement.JupiterPMAPI{Base: a.cfg.Trading.JupiterPMAPIURL, Key: a.cfg.Trading.JupiterAPIKey})
	}
	builderApprovals := builderfee.NewApprover(a.db.app.DB, a.c.hl, a.cfg.Trading.BuilderMaxFee, a.log).WithAlerter(a.alerts)
	builderClaims := builderfee.NewClaimer(a.db.app.DB, a.c.hl, a.c.signer, decimal.RequireFromString(a.cfg.Trading.BuilderClaimMinUSDC), a.log)
	intents := intentcheck.New(a.db.app.DB, a.alerts, a.log, a.cfg.Chains.IntentStaleAfter, a.cfg.Chains.IntentStuckAfter)
	movements := movement.NewWorker(a.db.app.DB, a.mover, a.gate, builderfee.Completers(referral.Completers(allocation.Completers())), a.log).WithAlerter(a.alerts).
		WithSolana(movement.SolanaOptions{RPC: a.c.solana, Signer: a.c.signer.Solana(), FloatLamports: a.cfg.Chains.CustomerSOLFloat})
	accruer, payer := referral.NewAccruer(a.db.app.DB, a.log), referral.NewPayer(a.db.app.DB, a.allocation, a.alerts, a.log)
	openInterest := openinterest.New(a.db.app.DB, map[string]openinterest.Reader{
		openinterest.VenueHyperliquid: openinterest.Hyperliquid{States: a.c.hl},
		openinterest.VenuePhoenix:     openinterest.Phoenix{Venue: settlement.PhoenixAPI{Base: a.cfg.Trading.PhoenixAPIURL}},
	}, a.cfg.Chains.OpenInterestEvery, a.log)
	jobs := []job{
		{"movements", every, counted(movements.RunOnce)},
		{"payouts", every, counted(func(ctx context.Context) (int, error) { return a.payouts.DispatchOnce(ctx, 0) })},
		{"reserve", every, counted(a.reserve.RunOnce)},
		{"unattributed returns", every, counted(a.returnPoster().PostReturns)},
		{"deposit sweep retries", every, counted(transit.NewSweeper(a.db.app.DB).RetryFailed)},
		{"reconciliation", a.cfg.Chains.ReconcileEvery, func(ctx context.Context) error {
			_, err := a.reconciler.Run(ctx, reconcile.Scope{Kind: reconcile.ScopeAll})
			if errors.Is(err, reconcile.ErrRunInProgress) {
				return nil
			}
			return err
		}},
		{"housekeeping", a.cfg.Chains.HousekeepingEvery, func(ctx context.Context) error {
			if _, err := snap.Run(ctx); err != nil {
				return err
			}
			_, err := checkpoints.Run(ctx)
			if errors.Is(err, housekeeping.ErrStoreNotConfigured) {
				unanchored(err)
				return nil
			}
			return err
		}},
		{"transit", every, counted(executor.RunOnce)},
		{"solana event reclaim", a.cfg.Chains.HousekeepingEvery, counted(executor.ReclaimEventAccounts)},
		{"gas", every, counted(gasWorker.RunOnce)},
		{"fee release", every, counted(feeReleaser.ReleaseOnce)},
		{"till payout allowlist", every, counted(allowlist.RunOnce)},
		{"float", a.cfg.Chains.FloatCheckEvery, counted(floatWorker.RunOnce)},
		{"settlement", a.cfg.Chains.SettlementEvery, counted(settlementWorker.RunOnce)},
		{"builder approvals", a.cfg.Trading.BuilderApprovalEvery, counted(builderApprovals.RunOnce)},
		{"builder claims", a.cfg.Trading.BuilderClaimEvery, counted(builderClaims.RunOnce)},
		{"intent check", a.cfg.Chains.IntentCheckEvery, counted(intents.RunOnce)},
		{"referral accrual", a.cfg.Chains.ReferralEvery, counted(accruer.RunOnce)},
		{"referral payouts", a.cfg.Chains.ReferralEvery, counted(payer.RunOnce)},
		{"open interest", a.cfg.Chains.OpenInterestEvery, counted(openInterest.RunOnce)},
	}
	for _, r := range readers {
		jobs = append(jobs, job{"chain reader " + r.Chain(), a.cfg.Chains.ReaderInterval, r.Scan})
	}
	return jobs, nil
}

// counted adapts a round that reports how much it did to one that only reports failure.
func counted(run func(context.Context) (int, error)) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := run(ctx)
		return err
	}
}

// executor builds the transit executor over every configured chain, signing through the one gate and signer.
func (a *app) executor() (*transit.Executor, error) {
	network := cctp.Network(a.cfg.Deployment.Network)
	addrs, ok := cctp.AddressesFor(network)
	if !ok {
		return nil, fmt.Errorf("no CCTP addresses for network %q", network)
	}
	chains := map[string]transit.Chain{
		seed.ChainSolana: transit.NewSolanaChain(a.c.solana, a.c.signer.Solana(), transit.SquadsMultisig([]byte(a.cfg.Secrets.SquadsCreateKey)), addrs, solanaCheckWait),
	}
	for chainID, client := range a.c.evm {
		d, _ := safe.DeploymentFor(a.evmIDs[chainID])
		chains[chainID] = transit.NewEVMChain(client, a.c.signer, a.evmIDs[chainID], d, a.c.cctp)
	}
	if hyperEVM, ok := a.c.evm[seed.ChainHyperEVM]; ok {
		chains[seed.ChainHyperCore] = transit.NewHyperCoreChain(a.c.hl, hyperEVM, addrs)
	}
	return transit.New(a.db.app.DB, chains, a.c.iris, a.gate, a.log, transit.Options{Network: network, Fees: a.fees, Alerts: a.alerts, Payouts: a.payouts})
}

// chainReaders builds one reader per configured chain; confirmed deposits are credited and their sweeps queued.
func (a *app) chainReaders(ctx context.Context) ([]*chainreader.Reader, error) {
	processor := deposit.NewProcessor(transit.DepositSweeps{}, a.log)
	reader := func(chainID string, source chainreader.Source, start int64) *chainreader.Reader {
		return chainreader.New(a.db.app.DB, source, processor, chainreader.Config{ChainID: chainID, StartBlock: start}, a.log).WithAlerter(a.alerts)
	}
	starts := map[string]int64{seed.ChainBase: a.cfg.Chains.BaseStartBlock, seed.ChainHyperEVM: a.cfg.Chains.HyperEVMStartBlock}
	var out []*chainreader.Reader
	for chainID, client := range a.c.evm {
		out = append(out, reader(chainID, chainreader.NewEVMSource(client), starts[chainID]))
	}
	solUSDC, err := store.USDC(ctx, a.db.app, seed.ChainSolana)
	if err != nil || solUSDC.ContractAddress == nil {
		return nil, errors.Join(errors.New("solana USDC is not seeded; run migrate first"), err)
	}
	out = append(out, reader(seed.ChainSolana, chainreader.NewSolanaSource(a.c.solana, []string{*solUSDC.ContractAddress}), a.cfg.Chains.SolanaStartSlot))
	coreUSDC, err := store.USDC(ctx, a.db.app, seed.ChainHyperCore)
	if err != nil || coreUSDC.ContractAddress == nil {
		return nil, errors.Join(errors.New("HyperCore USDC is not seeded; run migrate first"), err)
	}
	core := chainreader.NewHyperCoreSource(a.c.hl, *coreUSDC.ContractAddress, coreUSDC.Decimals, nil)
	return append(out, reader(seed.ChainHyperCore, core, a.cfg.Chains.HyperCoreStartMS)), nil
}
