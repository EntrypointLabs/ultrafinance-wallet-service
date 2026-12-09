// Package config reads the wallet service's settings from environment variables into one struct per section; every
// section with a Validate method checks itself and the first failure stops startup. LoadDatabase reads only what
// migrations need. Secrets are never logged or stored. The business Redis is read from REDIS_BUSINESS_*, with the old
// REDIS_* names accepted with a warning.
package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/abuse"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/email"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	kitredis "github.com/EntrypointLabs/ultrafinance-kit/redis"
	"github.com/caarlos0/env/v11"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"go.uber.org/zap/zapcore"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the two kinds of deployment: real money on mainnets, or the sandbox on testnets.
const (
	NetworkMainnet = "mainnet"
	NetworkTestnet = "testnet"
)

// Server holds the HTTP server, logging, limits and timeouts read from the environment.
type Server struct {
	HTTPAddr          string        `env:"HTTP_ADDR" envDefault:":8082"`
	LogLevel          zapcore.Level `env:"LOG_LEVEL" envDefault:"info"`
	LogFormat         logger.Format `env:"LOG_FORMAT" envDefault:"json"`
	ServiceName       string        `env:"SERVICE_NAME" envDefault:"ultrafinance-wallet-service"`
	ServiceVersion    string        `env:"SERVICE_VERSION" envDefault:"dev"`
	GinMode           string        `env:"GIN_MODE" envDefault:"release"`
	TrustedProxies    []string      `env:"TRUSTED_PROXIES" envSeparator:","`
	RateLimitRPS      float64       `env:"RATE_LIMIT_RPS" envDefault:"20"`
	RateLimitBurst    int           `env:"RATE_LIMIT_BURST" envDefault:"40"`
	RequestTimeout    time.Duration `env:"REQUEST_TIMEOUT" envDefault:"30s"`
	ReadTimeout       time.Duration `env:"READ_TIMEOUT" envDefault:"15s"`
	ReadHeaderTimeout time.Duration `env:"READ_HEADER_TIMEOUT" envDefault:"10s"`
	HTTPWriteTimeout  time.Duration `env:"HTTP_WRITE_TIMEOUT" envDefault:"40s"`
	IdleTimeout       time.Duration `env:"IDLE_TIMEOUT" envDefault:"120s"`
	MaxHeaderBytes    int           `env:"MAX_HEADER_BYTES" envDefault:"65536"`
	MaxBodyBytes      int64         `env:"MAX_BODY_BYTES" envDefault:"1048576"`
	GzipThreshold     int           `env:"GZIP_THRESHOLD_BYTES" envDefault:"5120"`
	ShutdownTimeout   time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"45s"`
	DrainDelay        time.Duration `env:"DRAIN_DELAY" envDefault:"5s"`
	IdempotencyTTL    time.Duration `env:"IDEMPOTENCY_TTL" envDefault:"24h"`
	IdempotencyLock   time.Duration `env:"IDEMPOTENCY_LOCK" envDefault:"60s"`
	APIKeyLastUsed    time.Duration `env:"API_KEY_LAST_USED_EVERY" envDefault:"1m"`
}

// Postgres holds the database connection settings read from the environment.
type Postgres struct {
	Host     string `env:"POSTGRES_HOST,required,notEmpty"`
	Port     string `env:"POSTGRES_PORT" envDefault:"5432"`
	User     string `env:"POSTGRES_USER,required,notEmpty"`
	Password string `env:"POSTGRES_PASSWORD"`
	Database string `env:"POSTGRES_DB,required,notEmpty"`
	SSLMode  string `env:"POSTGRES_SSLMODE" envDefault:"require"`
	MaxOpen  int    `env:"POSTGRES_MAX_OPEN_CONNS" envDefault:"25"`
	MaxIdle  int    `env:"POSTGRES_MAX_IDLE_CONNS" envDefault:"10"`
	LogSQL   bool   `env:"POSTGRES_LOG_QUERIES" envDefault:"false"`
}

// Roles holds the logins for the uf_platform pool (setup and staff postings) and the uf_reconciler pool (reconciliation and checkpoints).
type Roles struct {
	PlatformUser       string `env:"POSTGRES_PLATFORM_USER,required,notEmpty"`
	PlatformPassword   string `env:"POSTGRES_PLATFORM_PASSWORD"`
	ReconcilerUser     string `env:"POSTGRES_RECONCILER_USER,required,notEmpty"`
	ReconcilerPassword string `env:"POSTGRES_RECONCILER_PASSWORD"`
}

// Migrate holds the login only the migrate command uses, a role that may create roles and own tables; the server runs as POSTGRES_USER.
type Migrate struct {
	User     string `env:"MIGRATE_POSTGRES_USER,required,notEmpty"`
	Password string `env:"MIGRATE_POSTGRES_PASSWORD"`
}

// Auth holds which token issuers the service accepts for staff and other services, and the key it signs its own service tokens with.
type Auth struct {
	Audience        string            `env:"AUTH_AUDIENCE" envDefault:"ultrafinance-wallet-service"`
	StaffIssuer     string            `env:"AUTH_STAFF_ISSUER,required,notEmpty"`
	StaffJWKSURL    string            `env:"AUTH_STAFF_JWKS_URL,required,notEmpty"`
	StaffAlgorithms []string          `env:"AUTH_STAFF_ALGORITHMS" envSeparator:"," envDefault:"EdDSA,ES256"`
	StaffAudience   string            `env:"AUTH_STAFF_AUDIENCE"`
	ServiceIssuers  map[string]string `env:"AUTH_SERVICE_ISSUERS" envSeparator:"," envKeyValSeparator:"="`
	ClockSkew       time.Duration     `env:"AUTH_CLOCK_SKEW" envDefault:"30s"`
	SigningKey      string            `env:"AUTH_SIGNING_KEY"`
	SigningKeyID    string            `env:"AUTH_SIGNING_KEY_ID"`
}

// Privy holds the Privy app credentials and the authorization key the server signs wallet requests with.
type Privy struct {
	AppID                string            `env:"PRIVY_APP_ID,required,notEmpty"`
	AppSecret            string            `env:"PRIVY_APP_SECRET,required,notEmpty"`
	BaseURL              string            `env:"PRIVY_BASE_URL" envDefault:"https://api.privy.io"`
	AuthorizationKey     string            `env:"PRIVY_AUTHORIZATION_PRIVATE_KEY"`
	AuthorizationKeyID   string            `env:"PRIVY_AUTHORIZATION_KEY_ID"`
	CustomerPolicyID     string            `env:"PRIVY_CUSTOMER_WALLET_POLICY_ID"`
	CustomerSolanaPolicy string            `env:"PRIVY_CUSTOMER_SOLANA_WALLET_POLICY_ID"`
	DepositPolicyIDs     map[string]string `env:"PRIVY_DEPOSIT_POLICY_IDS" envSeparator:"," envKeyValSeparator:"="`
	DepositChains        []string          `env:"DEPOSIT_CHAINS" envSeparator:"," envDefault:"base,solana"`
	TillConditionSetID   string            `env:"PRIVY_HYPERCORE_TILL_CONDITION_SET_ID"`
	TillPayoutSetIDs     map[string]string `env:"PRIVY_TILL_PAYOUT_CONDITION_SET_IDS" envSeparator:"," envKeyValSeparator:"="`
	SolanaTillCCTPBurns  bool              `env:"PRIVY_SOLANA_TILL_CCTP_BURNS" envDefault:"false"`
}

// Deployment holds the network the deployment runs on; migrations read it too, to seed that network's chains.
type Deployment struct {
	Network string `env:"CHAIN_NETWORK" envDefault:"testnet"`
}

// Chains holds each chain's RPC address, where each reader starts on a fresh database (0 means the chain's head), the background intervals and the SOL float customer Solana wallets are topped up to.
type Chains struct {
	BaseRPCURL         string        `env:"BASE_RPC_URL,required,notEmpty"`
	HyperEVMRPCURL     string        `env:"HYPEREVM_RPC_URL"`
	RPCTimeout         time.Duration `env:"EVM_RPC_TIMEOUT" envDefault:"20s"`
	BaseStartBlock     int64         `env:"BASE_START_BLOCK" envDefault:"0"`
	SolanaStartSlot    int64         `env:"SOLANA_START_SLOT" envDefault:"0"`
	HyperEVMStartBlock int64         `env:"HYPEREVM_START_BLOCK" envDefault:"0"`
	HyperCoreStartMS   int64         `env:"HYPERCORE_START_MS" envDefault:"0"`
	ReaderInterval     time.Duration `env:"CHAIN_READER_INTERVAL" envDefault:"5s"`
	ReconcileEvery     time.Duration `env:"RECONCILE_EVERY" envDefault:"10m"`
	FloatCheckEvery    time.Duration `env:"TILL_FLOAT_CHECK_EVERY" envDefault:"1m"`
	WorkerEvery        time.Duration `env:"WORKER_INTERVAL" envDefault:"5s"`
	WorkerMaxBackoff   time.Duration `env:"WORKER_MAX_BACKOFF" envDefault:"5m"`
	WorkerAlertAfter   int           `env:"WORKER_ALERT_AFTER" envDefault:"5"`
	WorkBackoffMax     time.Duration `env:"WORK_BACKOFF_MAX" envDefault:"5m"`
	IntentCheckEvery   time.Duration `env:"INTENT_CHECK_EVERY" envDefault:"1m"`
	IntentStaleAfter   time.Duration `env:"INTENT_STALE_AFTER" envDefault:"15m"`
	IntentStuckAfter   time.Duration `env:"INTENT_STUCK_AFTER" envDefault:"2h"`
	HousekeepingEvery  time.Duration `env:"HOUSEKEEPING_EVERY" envDefault:"1h"`
	SettlementEvery    time.Duration `env:"SETTLEMENT_EVERY" envDefault:"30s"`
	ReferralEvery      time.Duration `env:"REFERRAL_EVERY" envDefault:"30s"`
	OpenInterestEvery  time.Duration `env:"OPEN_INTEREST_EVERY" envDefault:"15m"`
	CustomerSOLFloat   uint64        `env:"SOLANA_CUSTOMER_SOL_FLOAT_LAMPORTS" envDefault:"10000000"`
	Solana             solana.Config
}

// CCTP holds the Circle attestation service address and the fee ceiling for fast transfers.
type CCTP struct {
	IrisURL       string `env:"CCTP_IRIS_URL" envDefault:"https://iris-api-sandbox.circle.com"`
	MaxFastFeeBPS int    `env:"CCTP_MAX_FAST_FEE_BPS" envDefault:"10"`
}

// Hyperliquid holds the API address for customer accounts and HyperCore transfers, its backup addresses (none unless set) and the HTTP limits.
type Hyperliquid struct {
	APIURL       string        `env:"HYPERLIQUID_API_URL" envDefault:"https://api.hyperliquid-testnet.xyz"`
	FallbackURLs []string      `env:"HYPERLIQUID_WALLET_FALLBACK_URLS" envSeparator:","`
	Timeout      time.Duration `env:"HYPERLIQUID_HTTP_TIMEOUT" envDefault:"15s"`
	Venue        hyperliquid.Config
}

// Kit returns the shared Hyperliquid settings with this service's address and backups in place.
func (h Hyperliquid) Kit() hyperliquid.Config {
	c := h.Venue
	c.APIURL, c.APIFallbackURLs = h.APIURL, h.FallbackURLs
	return c
}

// Secrets holds the key used to fingerprint stored retry requests and the secret Squads create keys are derived from.
type Secrets struct {
	IdempotencyKey  string `env:"IDEMPOTENCY_HMAC_KEY,required,notEmpty"`
	SquadsCreateKey string `env:"SQUADS_CREATE_KEY_SECRET,required,notEmpty"`
}

// Staff holds where staff alerts go and the email settings they are sent with; with no address alerts are only logged.
type Staff struct {
	AlertEmail string `env:"STAFF_ALERT_EMAIL"`
	Email      email.Env
}

// Prices names the gas price source, which must stay empty until one is supported, and the margin in basis points added to every fee held.
type Prices struct {
	Source       string `env:"GAS_PRICE_SOURCE"`
	FeeMarginBps int64  `env:"FEE_HOLD_MARGIN_BPS" envDefault:"5000"`
}

// Anchor holds the locked S3 bucket ledger checkpoint digests are copied to; with no bucket checkpoints stay unanchored, with one it is checked at startup.
type Anchor struct {
	Bucket          string `env:"ANCHOR_S3_BUCKET"`
	Region          string `env:"ANCHOR_S3_REGION"`
	Prefix          string `env:"ANCHOR_S3_PREFIX" envDefault:"ledger"`
	KMSKeyID        string `env:"ANCHOR_S3_KMS_KEY_ID"`
	RetentionYears  int    `env:"ANCHOR_S3_RETENTION_YEARS" envDefault:"10"`
	Endpoint        string `env:"ANCHOR_S3_ENDPOINT"`
	UsePathStyle    bool   `env:"ANCHOR_S3_PATH_STYLE" envDefault:"false"`
	AccessKeyID     string `env:"ANCHOR_S3_ACCESS_KEY_ID"`
	SecretAccessKey string `env:"ANCHOR_S3_SECRET_ACCESS_KEY"`
}

// Enabled reports whether a bucket is set, so digests are anchored.
func (a Anchor) Enabled() bool {
	return a.Bucket != ""
}

// Config gathers every settings section the service needs to start.
type Config struct {
	Server      Server
	Postgres    Postgres
	Migrate     Migrate
	Roles       Roles
	Deployment  Deployment
	Auth        Auth
	Privy       Privy
	Chains      Chains
	CCTP        CCTP
	Hyperliquid Hyperliquid
	Secrets     Secrets
	Staff       Staff
	Prices      Prices
	Anchor      Anchor
	Redis       Redis
	Trading     Trading
	Vendoring   Vendoring
	Routing     Routing
	Abuse       abuse.Settings
}

// Redis holds the business Redis (REDIS_BUSINESS_*) rate limits and lockouts are counted on first, with Postgres behind it, and a warning for each old REDIS_* name used; empty counts them in Postgres alone, which mainnet refuses.
type Redis struct {
	Addrs    []string `env:"ADDRS" envSeparator:","`
	Username string   `env:"USERNAME"`
	Password string   `env:"PASSWORD"`
	DB       int      `env:"DB" envDefault:"0"`
	TLS      bool     `env:"TLS" envDefault:"false"`
	Warnings []string
}

// loadRedis reads the business Redis from REDIS_BUSINESS_*, taking an old REDIS_* name only when its new name is
// unset and refusing the two set to different values.
func loadRedis() (Redis, error) {
	params, err := env.GetFieldParams(&Redis{})
	if err != nil {
		return Redis{}, fmt.Errorf("config: %w", err)
	}
	names := make([]string, len(params))
	for i, p := range params {
		names[i] = p.Key
	}
	environ, warnings, err := kitredis.BusinessEnv(env.ToMap(os.Environ()), names)
	if err != nil {
		return Redis{}, fmt.Errorf("config: %w", err)
	}
	r := Redis{Warnings: warnings}
	if err := env.ParseWithOptions(&r, env.Options{Prefix: kitredis.BusinessEnvPrefix, Environment: environ}); err != nil {
		return Redis{}, fmt.Errorf("config: %w", err)
	}
	return r, nil
}

// Enabled reports whether a Redis address is set.
func (r Redis) Enabled() bool {
	return len(r.Addrs) > 0
}

// Trading holds the trade-signing defaults: price band in basis points, per-business rate and burst, how long venue
// prices and a business's trading policy are reused, the most USDC one order on any venue may move and a customer's orders may move in 24 hours; the
// programs each Solana venue may call (the routing service's defaults), the co-signers World and Jupiter prediction
// markets add to their own orders, and the highest compute unit price; Phoenix's API, which Phoenix trades and
// collateral moves are settled from, and its onboarder, the one extra signer a Phoenix registration may carry (unset:
// none); Jupiter's prediction market API and key, which jupiter_pm orders are settled from (no key: not settled); and the builder fee: the rate up to which customer wallets approve our
// builder, in tenths of a basis point, how often approvals and claims run, and the least unclaimed USDC worth claiming.
type Trading struct {
	PriceBandBps         int           `env:"TRADE_PRICE_BAND_BPS" envDefault:"500"`
	SignRPS              float64       `env:"TRADE_SIGN_RPS" envDefault:"20"`
	SignBurst            int           `env:"TRADE_SIGN_BURST" envDefault:"40"`
	MarketTTL            time.Duration `env:"TRADE_MARKET_TTL" envDefault:"2s"`
	PolicyTTL            time.Duration `env:"TRADE_POLICY_CACHE_TTL" envDefault:"10s"`
	MaxOrderUSDC         string        `env:"TRADE_MAX_ORDER_USDC" envDefault:"100000"`
	MaxDailyTurnoverUSDC string        `env:"TRADE_MAX_DAILY_TURNOVER_USDC" envDefault:"1000000"`
	JupiterPrograms      []string      `env:"SOLANA_VENUE_PROGRAMS_JUPITER" envSeparator:"," envDefault:"JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"`
	PhoenixPrograms      []string      `env:"SOLANA_VENUE_PROGRAMS_PHOENIX" envSeparator:"," envDefault:"EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih,EMBERpYNE6ehWmXymZZS2skiFmCa9V5dp14e1iduM5qy"`
	WorldPrograms        []string      `env:"SOLANA_VENUE_PROGRAMS_WORLD" envSeparator:"," envDefault:"DF1ow4tspfHX9JwWJsAb9epbkA8hmpSEAtxXy1V27QBH,prediCtPZCttYMvm2W3PtxmMxLmT1dtN7riU6Cxh6tM"`
	JupiterPMPrograms    []string      `env:"SOLANA_VENUE_PROGRAMS_JUPITER_PM" envSeparator:"," envDefault:"3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp"`
	WorldCoSigners       []string      `env:"SOLANA_VENUE_COSIGNERS_WORLD" envSeparator:","`
	JupiterPMCoSigners   []string      `env:"SOLANA_VENUE_COSIGNERS_JUPITER_PM" envSeparator:"," envDefault:"AJooF3xRkSx1PUC5Y9dNZHy9LMHcx5xKhPxj4iW4jepf"`
	MaxComputeUnitPrice  uint64        `env:"SOLANA_VENUE_MAX_COMPUTE_UNIT_PRICE" envDefault:"5000000"`
	PhoenixAPIURL        string        `env:"PHOENIX_API_URL" envDefault:"https://perp-api.phoenix.trade"`
	PhoenixOnboarder     string        `env:"PHOENIX_ONBOARDER"`
	JupiterPMAPIURL      string        `env:"JUPITER_PM_API_URL" envDefault:"https://api.jup.ag/prediction/v1"`
	JupiterAPIKey        string        `env:"JUPITER_API_KEY"`
	BuilderMaxFee        int           `env:"BUILDER_MAX_FEE_TENTH_BPS" envDefault:"100"`
	BuilderApprovalEvery time.Duration `env:"BUILDER_APPROVAL_EVERY" envDefault:"1m"`
	BuilderClaimEvery    time.Duration `env:"BUILDER_CLAIM_EVERY" envDefault:"24h"`
	BuilderClaimMinUSDC  string        `env:"BUILDER_CLAIM_MIN_USDC" envDefault:"1"`
}

// Validate checks the band is between 1 and 5000 basis points, the rate and burst positive, the price reuse short, both
// USDC caps positive, the builder cap within Hyperliquid's perps maximum, the builder intervals positive, the claim
// minimum a number and Phoenix's and Jupiter's prediction market APIs https URLs.
func (t Trading) Validate() error {
	if t.BuilderMaxFee < 1 || t.BuilderMaxFee > 100 {
		return errors.New("BUILDER_MAX_FEE_TENTH_BPS must be between 1 and 100 (0.1%, Hyperliquid's perps maximum)")
	}
	if t.BuilderApprovalEvery <= 0 || t.BuilderClaimEvery <= 0 {
		return errors.New("BUILDER_APPROVAL_EVERY and BUILDER_CLAIM_EVERY must be positive")
	}
	if m, err := decimal.NewFromString(t.BuilderClaimMinUSDC); err != nil || m.IsNegative() {
		return errors.New("BUILDER_CLAIM_MIN_USDC must be a number of USDC, zero or more")
	}
	if t.PriceBandBps < 1 || t.PriceBandBps > 5000 {
		return errors.New("TRADE_PRICE_BAND_BPS must be between 1 and 5000")
	}
	if t.SignRPS <= 0 || t.SignBurst < 1 {
		return errors.New("TRADE_SIGN_RPS must be positive and TRADE_SIGN_BURST at least 1")
	}
	if t.MarketTTL <= 0 || t.MarketTTL > time.Minute {
		return errors.New("TRADE_MARKET_TTL must be positive and at most 1m")
	}
	if t.PolicyTTL < 0 || t.PolicyTTL > time.Minute {
		return errors.New("TRADE_POLICY_CACHE_TTL must be between 0 and 1m")
	}
	if m, err := decimal.NewFromString(t.MaxOrderUSDC); err != nil || !m.IsPositive() {
		return errors.New("TRADE_MAX_ORDER_USDC must be a positive number of USDC")
	}
	if m, err := decimal.NewFromString(t.MaxDailyTurnoverUSDC); err != nil || !m.IsPositive() {
		return errors.New("TRADE_MAX_DAILY_TURNOVER_USDC must be a positive number of USDC")
	}
	if !isHTTPS(t.PhoenixAPIURL) {
		return errors.New("PHOENIX_API_URL must be an https URL")
	}
	if !isHTTPS(t.JupiterPMAPIURL) {
		return errors.New("JUPITER_PM_API_URL must be an https URL")
	}
	if _, err := sol.PublicKeyFromBase58(t.PhoenixOnboarder); t.PhoenixOnboarder != "" && err != nil {
		return errors.New("PHOENIX_ONBOARDER must be a Solana public key")
	}
	if _, err := t.SolanaPrograms(); err != nil {
		return err
	}
	if _, err := t.SolanaCoSigners(); err != nil {
		return err
	}
	return nil
}

// SolanaPrograms returns each Solana venue's program list as public keys, refusing an empty list or a key that does not parse.
func (t Trading) SolanaPrograms() (map[string][]sol.PublicKey, error) {
	lists := map[string][]string{"jupiter": t.JupiterPrograms, "phoenix": t.PhoenixPrograms, "world": t.WorldPrograms, "jupiter_pm": t.JupiterPMPrograms}
	out := make(map[string][]sol.PublicKey, len(lists))
	for venue, list := range lists {
		if len(list) == 0 {
			return nil, fmt.Errorf("SOLANA_VENUE_PROGRAMS_%s must name at least one program", strings.ToUpper(venue))
		}
		keys, err := publicKeys("SOLANA_VENUE_PROGRAMS_"+strings.ToUpper(venue), list)
		if err != nil {
			return nil, err
		}
		out[venue] = keys
	}
	return out, nil
}

// SolanaCoSigners returns the keys each co-signed venue's own signer may be; an empty list lets no co-signer through.
func (t Trading) SolanaCoSigners() (map[string][]sol.PublicKey, error) {
	out := map[string][]sol.PublicKey{}
	for venue, list := range map[string][]string{"world": t.WorldCoSigners, "jupiter_pm": t.JupiterPMCoSigners} {
		keys, err := publicKeys("SOLANA_VENUE_COSIGNERS_"+strings.ToUpper(venue), list)
		if err != nil {
			return nil, err
		}
		out[venue] = keys
	}
	return out, nil
}

// publicKeys parses a setting's list of Solana public keys, skipping blanks and naming the setting when one does not parse.
func publicKeys(name string, list []string) ([]sol.PublicKey, error) {
	keys := []sol.PublicKey{}
	for _, raw := range list {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		key, err := sol.PublicKeyFromBase58(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a public key", name, raw)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// Onboarder returns Phoenix's onboarder key, or the zero key when PHOENIX_ONBOARDER is unset.
func (t Trading) Onboarder() sol.PublicKey {
	key, err := sol.PublicKeyFromBase58(t.PhoenixOnboarder)
	if err != nil {
		return sol.PublicKey{}
	}
	return key
}

// validator is any settings section that can check its own values.
type validator interface {
	Validate() error
}

// Load reads all settings from the environment and checks that each section is valid.
func Load() (Config, error) {
	var cfg Config
	if err := load(&cfg.Server, &cfg.Postgres, &cfg.Roles, &cfg.Deployment, &cfg.Auth, &cfg.Privy, &cfg.Chains, &cfg.CCTP,
		&cfg.Hyperliquid, &cfg.Secrets, &cfg.Staff, &cfg.Prices, &cfg.Anchor, &cfg.Trading, &cfg.Vendoring, &cfg.Routing, &cfg.Abuse); err != nil {
		return cfg, err
	}
	if cfg.Vendoring.Enabled() && cfg.Auth.SigningKey == "" {
		return cfg, errors.New("config: AUTH_SIGNING_KEY must be set when VENDORING_URL is: the wallet calls vendoring with its own service tokens")
	}
	redis, err := loadRedis()
	if err != nil {
		return cfg, err
	}
	cfg.Redis = redis
	return cfg, errors.Join(cfg.checkMainnetAnchor(), cfg.checkMainnetRedis(), cfg.checkMainnetPolicies(), cfg.checkMainnetEndpoints())
}

// testnetMarkers are host labels that name a test network or sandbox, as in sepolia.base.org, api.devnet.solana.com,
// rpc.hyperliquid-testnet.xyz and iris-api-sandbox.circle.com.
var testnetMarkers = []string{"sepolia", "devnet", "testnet", "sandbox"}

// testnetHost reports whether a URL's host, split on dots and dashes, carries a label naming a test network or sandbox.
func testnetHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	labels := strings.FieldsFunc(strings.ToLower(u.Hostname()), func(r rune) bool { return r == '.' || r == '-' })
	return slices.ContainsFunc(labels, func(l string) bool { return slices.Contains(testnetMarkers, l) })
}

// checkMainnetEndpoints refuses to run on mainnet when Circle's attestation service, a chain RPC or the Hyperliquid
// API points at a test network or sandbox host, naming only the setting so no keyed URL is printed.
func (c Config) checkMainnetEndpoints() error {
	if c.Deployment.Network != NetworkMainnet {
		return nil
	}
	var errs []error
	settings := []struct{ name, url string }{
		{"CCTP_IRIS_URL", c.CCTP.IrisURL},
		{"BASE_RPC_URL", c.Chains.BaseRPCURL},
		{"HYPEREVM_RPC_URL", c.Chains.HyperEVMRPCURL},
		{"SOLANA_RPC_URL", c.Chains.Solana.RPCURL},
		{"HYPERLIQUID_API_URL", c.Hyperliquid.APIURL},
	}
	for _, u := range c.Hyperliquid.FallbackURLs {
		settings = append(settings, struct{ name, url string }{"HYPERLIQUID_WALLET_FALLBACK_URLS", u})
	}
	for _, s := range settings {
		if testnetHost(s.url) {
			errs = append(errs, fmt.Errorf("config: %s points at a testnet or sandbox host when CHAIN_NETWORK is mainnet", s.name))
		}
	}
	if mainnet, err := c.Hyperliquid.Kit().Mainnet(); err != nil || !mainnet {
		errs = append(errs, errors.New("config: HYPERLIQUID_API_URL and HYPERLIQUID_WALLET_FALLBACK_URLS must be hosts in HYPERLIQUID_MAINNET_HOSTS when CHAIN_NETWORK is mainnet"))
	}
	return errors.Join(errs...)
}

// checkMainnetPolicies refuses to run on mainnet unless every customer wallet and deposit address gets a Privy policy.
func (c Config) checkMainnetPolicies() error {
	if c.Deployment.Network != NetworkMainnet {
		return nil
	}
	var errs []error
	if c.Privy.CustomerPolicyID == "" {
		errs = append(errs, errors.New("config: PRIVY_CUSTOMER_WALLET_POLICY_ID is required when CHAIN_NETWORK is mainnet"))
	}
	for _, chain := range c.Privy.DepositChains {
		if c.Privy.DepositPolicyIDs[chain] == "" {
			errs = append(errs, fmt.Errorf("config: PRIVY_DEPOSIT_POLICY_IDS needs a policy for %s when CHAIN_NETWORK is mainnet", chain))
		}
	}
	return errors.Join(errs...)
}

// checkMainnetRedis refuses to run on mainnet without Redis, so rate limits are shared by every replica.
func (c Config) checkMainnetRedis() error {
	if c.Deployment.Network == NetworkMainnet && !c.Redis.Enabled() {
		return errors.New("config: REDIS_BUSINESS_ADDRS is required when CHAIN_NETWORK is mainnet")
	}
	return nil
}

// checkMainnetAnchor refuses to run on mainnet without a bucket for ledger checkpoint digests.
func (c Config) checkMainnetAnchor() error {
	if c.Deployment.Network == NetworkMainnet && !c.Anchor.Enabled() {
		return errors.New("config: ANCHOR_S3_BUCKET is required when CHAIN_NETWORK is mainnet")
	}
	return nil
}

// LoadVerifier reads the server, database, reconciler login and anchor settings the checkpoint verifier needs.
func LoadVerifier() (Config, error) {
	var cfg Config
	return cfg, load(&cfg.Server, &cfg.Postgres, &cfg.Roles, &cfg.Anchor)
}

// LoadDatabase reads only the server, database, migrate login and network settings that migrations and the seed need.
func LoadDatabase() (Config, error) {
	var cfg Config
	return cfg, load(&cfg.Server, &cfg.Postgres, &cfg.Migrate, &cfg.Deployment)
}

// load reads the given settings sections from the environment and checks each one.
func load(targets ...any) error {
	for _, t := range targets {
		if err := env.Parse(t); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}
	for _, t := range targets {
		if v, ok := t.(validator); ok {
			if err := v.Validate(); err != nil {
				return fmt.Errorf("config: %w", err)
			}
		}
	}
	return nil
}

// Validate checks that the server settings are positive, consistent with each other and in allowed ranges.
func (s *Server) Validate() error {
	var errs []error
	for name, v := range map[string]int64{
		"RATE_LIMIT_BURST":        int64(s.RateLimitBurst),
		"REQUEST_TIMEOUT":         int64(s.RequestTimeout),
		"READ_TIMEOUT":            int64(s.ReadTimeout),
		"READ_HEADER_TIMEOUT":     int64(s.ReadHeaderTimeout),
		"HTTP_WRITE_TIMEOUT":      int64(s.HTTPWriteTimeout),
		"IDLE_TIMEOUT":            int64(s.IdleTimeout),
		"MAX_HEADER_BYTES":        int64(s.MaxHeaderBytes),
		"MAX_BODY_BYTES":          s.MaxBodyBytes,
		"GZIP_THRESHOLD_BYTES":    int64(s.GzipThreshold),
		"SHUTDOWN_TIMEOUT":        int64(s.ShutdownTimeout),
		"IDEMPOTENCY_TTL":         int64(s.IdempotencyTTL),
		"IDEMPOTENCY_LOCK":        int64(s.IdempotencyLock),
		"API_KEY_LAST_USED_EVERY": int64(s.APIKeyLastUsed),
	} {
		if v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", name))
		}
	}
	if s.RateLimitRPS <= 0 {
		errs = append(errs, errors.New("RATE_LIMIT_RPS must be positive"))
	}
	if s.LogFormat != logger.FormatJSON && s.LogFormat != logger.FormatConsole {
		errs = append(errs, fmt.Errorf("LOG_FORMAT must be %s or %s", logger.FormatJSON, logger.FormatConsole))
	}
	if s.ServiceName == "" || s.ServiceVersion == "" {
		errs = append(errs, errors.New("SERVICE_NAME and SERVICE_VERSION must not be empty"))
	}
	if !slices.Contains([]string{gin.DebugMode, gin.ReleaseMode, gin.TestMode}, s.GinMode) {
		errs = append(errs, fmt.Errorf("GIN_MODE must be %s, %s or %s", gin.DebugMode, gin.ReleaseMode, gin.TestMode))
	}
	if s.HTTPWriteTimeout <= s.RequestTimeout {
		errs = append(errs, errors.New("HTTP_WRITE_TIMEOUT must exceed REQUEST_TIMEOUT"))
	}
	if s.DrainDelay < 0 || s.DrainDelay >= s.ShutdownTimeout {
		return errors.New("config: DRAIN_DELAY must be at least 0 and below SHUTDOWN_TIMEOUT")
	}
	if s.ShutdownTimeout < s.RequestTimeout {
		errs = append(errs, errors.New("SHUTDOWN_TIMEOUT must be at least REQUEST_TIMEOUT"))
	}
	if s.IdempotencyLock <= s.RequestTimeout {
		errs = append(errs, errors.New("IDEMPOTENCY_LOCK must exceed REQUEST_TIMEOUT, so a running request never loses its retry key"))
	}
	return errors.Join(errs...)
}

// As returns the database settings with another login, for the uf_platform and uf_reconciler pools.
func (p Postgres) As(user, password string) Postgres {
	p.User, p.Password = user, password
	return p
}

// Kit returns the database settings in the shape the shared Postgres package expects.
func (p *Postgres) Kit(applicationName string) postgres.Config {
	return postgres.Config{
		Host:            p.Host,
		Port:            p.Port,
		User:            p.User,
		Password:        p.Password,
		Database:        p.Database,
		SSLMode:         p.SSLMode,
		ApplicationName: applicationName,
		MaxOpenConns:    p.MaxOpen,
		MaxIdleConns:    p.MaxIdle,
	}
}

// Validate checks that the issuer settings are filled in, name only allowed staff signing methods and do not clash with each other.
func (a *Auth) Validate() error {
	var errs []error
	if a.Audience == "" {
		errs = append(errs, errors.New("AUTH_AUDIENCE must not be empty"))
	}
	if a.ClockSkew < 0 {
		errs = append(errs, errors.New("AUTH_CLOCK_SKEW must not be negative"))
	}
	if (a.SigningKey == "") != (a.SigningKeyID == "") {
		errs = append(errs, errors.New("AUTH_SIGNING_KEY and AUTH_SIGNING_KEY_ID must be set together"))
	}
	if err := auth.CheckAlgorithms(auth.User, a.StaffAlgorithms); len(a.StaffAlgorithms) > 0 && err != nil {
		errs = append(errs, fmt.Errorf("AUTH_STAFF_ALGORITHMS: %w", err))
	}
	for name, jwksURL := range a.ServiceIssuers {
		if name == "" || jwksURL == "" {
			errs = append(errs, errors.New("AUTH_SERVICE_ISSUERS entries must be name=jwksURL"))
		}
		if name == a.StaffIssuer {
			errs = append(errs, errors.New("AUTH_SERVICE_ISSUERS must not reuse AUTH_STAFF_ISSUER"))
		}
	}
	return errors.Join(errs...)
}

// Issuers lists the staff issuer first, with its signing methods and own audience, then each service issuer in name order.
func (a *Auth) Issuers() []auth.Issuer {
	issuers := []auth.Issuer{{Name: a.StaffIssuer, JWKSURL: a.StaffJWKSURL, Kind: auth.User, AllowedAlgs: a.StaffAlgorithms, Audience: a.StaffAudience}}
	for _, name := range slices.Sorted(maps.Keys(a.ServiceIssuers)) {
		issuers = append(issuers, auth.Issuer{Name: name, JWKSURL: a.ServiceIssuers[name], Kind: auth.Service})
	}
	return issuers
}

// Validate checks that the Privy address is https and the authorization key and its id are given together.
func (p *Privy) Validate() error {
	var errs []error
	if !isHTTPS(p.BaseURL) {
		errs = append(errs, errors.New("PRIVY_BASE_URL must be an https URL"))
	}
	if (p.AuthorizationKey == "") != (p.AuthorizationKeyID == "") {
		errs = append(errs, errors.New("PRIVY_AUTHORIZATION_PRIVATE_KEY and PRIVY_AUTHORIZATION_KEY_ID must be set together"))
	}
	return errors.Join(errs...)
}

// Validate checks the network name.
func (d *Deployment) Validate() error {
	if d.Network != NetworkMainnet && d.Network != NetworkTestnet {
		return fmt.Errorf("CHAIN_NETWORK must be %s or %s", NetworkMainnet, NetworkTestnet)
	}
	return nil
}

// Validate checks that the background intervals are positive, the intent ages are in order and no start block is negative.
func (c *Chains) Validate() error {
	var errs []error
	for _, d := range []time.Duration{c.ReaderInterval, c.ReconcileEvery, c.FloatCheckEvery, c.WorkerEvery, c.WorkerMaxBackoff, c.IntentCheckEvery, c.IntentStaleAfter, c.IntentStuckAfter, c.HousekeepingEvery, c.SettlementEvery, c.ReferralEvery, c.OpenInterestEvery} {
		if d <= 0 {
			errs = append(errs, errors.New("CHAIN_READER_INTERVAL, RECONCILE_EVERY, TILL_FLOAT_CHECK_EVERY, WORKER_INTERVAL, WORKER_MAX_BACKOFF, INTENT_CHECK_EVERY, INTENT_STALE_AFTER, INTENT_STUCK_AFTER, HOUSEKEEPING_EVERY, SETTLEMENT_EVERY, REFERRAL_EVERY and OPEN_INTEREST_EVERY must be positive"))
			break
		}
	}
	if c.IntentStuckAfter <= c.IntentStaleAfter {
		errs = append(errs, errors.New("INTENT_STUCK_AFTER must be longer than INTENT_STALE_AFTER"))
	}
	if c.WorkBackoffMax < 30*time.Second {
		errs = append(errs, errors.New("WORK_BACKOFF_MAX must be at least 30s"))
	}
	if c.WorkerAlertAfter <= 0 {
		errs = append(errs, errors.New("WORKER_ALERT_AFTER must be positive"))
	}
	if c.Solana.RPCURL == "" {
		errs = append(errs, errors.New("SOLANA_RPC_URL is required"))
	}
	if c.BaseStartBlock < 0 || c.SolanaStartSlot < 0 || c.HyperEVMStartBlock < 0 || c.HyperCoreStartMS < 0 {
		errs = append(errs, errors.New("chain start blocks must not be negative"))
	}
	return errors.Join(errs...)
}

// Validate checks that the Circle address is https and the fast fee ceiling is not negative.
func (c *CCTP) Validate() error {
	var errs []error
	if !isHTTPS(c.IrisURL) {
		errs = append(errs, errors.New("CCTP_IRIS_URL must be an https URL"))
	}
	if c.MaxFastFeeBPS < 0 {
		errs = append(errs, errors.New("CCTP_MAX_FAST_FEE_BPS must not be negative"))
	}
	return errors.Join(errs...)
}

// Validate checks that every Hyperliquid address is https and the timeout is positive.
func (h *Hyperliquid) Validate() error {
	var errs []error
	for _, u := range append([]string{h.APIURL}, h.FallbackURLs...) {
		if !isHTTPS(u) {
			errs = append(errs, errors.New("HYPERLIQUID_API_URL and HYPERLIQUID_WALLET_FALLBACK_URLS must be https URLs"))
			break
		}
	}
	if h.Timeout <= 0 {
		errs = append(errs, errors.New("HYPERLIQUID_HTTP_TIMEOUT must be positive"))
	}
	return errors.Join(errs...)
}

// Validate checks that the retry fingerprint key and the Squads secret are each at least 32 bytes.
func (s *Secrets) Validate() error {
	var errs []error
	if len(s.IdempotencyKey) < 32 {
		errs = append(errs, errors.New("IDEMPOTENCY_HMAC_KEY must be at least 32 characters"))
	}
	if len(s.SquadsCreateKey) < 32 {
		errs = append(errs, errors.New("SQUADS_CREATE_KEY_SECRET must be at least 32 bytes"))
	}
	return errors.Join(errs...)
}

// Validate refuses any gas price source, since none is supported yet, and a negative fee margin.
func (p *Prices) Validate() error {
	if p.Source != "" {
		return fmt.Errorf("GAS_PRICE_SOURCE %q is not supported; leave it empty", p.Source)
	}
	if p.FeeMarginBps < 0 {
		return errors.New("FEE_HOLD_MARGIN_BPS must not be negative")
	}
	return nil
}

// Validate checks a configured bucket names its region and KMS key and keeps digests a year or more, and that nothing else is set without a bucket.
func (a *Anchor) Validate() error {
	if !a.Enabled() {
		if a.Region != "" || a.KMSKeyID != "" || a.Endpoint != "" || a.AccessKeyID != "" {
			return errors.New("ANCHOR_S3_BUCKET is required when any other ANCHOR_S3_ setting is set")
		}
		return nil
	}
	var errs []error
	if a.Region == "" {
		errs = append(errs, errors.New("ANCHOR_S3_REGION is required with ANCHOR_S3_BUCKET"))
	}
	if a.KMSKeyID == "" {
		errs = append(errs, errors.New("ANCHOR_S3_KMS_KEY_ID is required with ANCHOR_S3_BUCKET"))
	}
	if a.RetentionYears < 1 {
		errs = append(errs, errors.New("ANCHOR_S3_RETENTION_YEARS must be at least 1"))
	}
	if (a.AccessKeyID == "") != (a.SecretAccessKey == "") {
		errs = append(errs, errors.New("ANCHOR_S3_ACCESS_KEY_ID and ANCHOR_S3_SECRET_ACCESS_KEY must be set together"))
	}
	if a.Endpoint != "" && !isHTTPS(a.Endpoint) {
		errs = append(errs, errors.New("ANCHOR_S3_ENDPOINT must be an https URL"))
	}
	return errors.Join(errs...)
}

// Vendoring holds where the vendoring service is, how its venue switches are read, and the issuer its own tokens carry.
type Vendoring struct {
	URL      string        `env:"VENDORING_URL"`
	Audience string        `env:"VENDORING_AUDIENCE" envDefault:"ultrafinance-vendoring-service"`
	Issuer   string        `env:"VENDORING_ISSUER" envDefault:"ultrafinance-vendoring-service"`
	CacheTTL time.Duration `env:"VENDORING_VENUE_CACHE_TTL" envDefault:"5s"`
	Timeout  time.Duration `env:"VENDORING_TIMEOUT" envDefault:"5s"`
}

// Enabled reports whether VENDORING_URL is set.
func (v *Vendoring) Enabled() bool {
	return v.URL != ""
}

// Validate checks the address is plain https or local http, the audience and issuer are set, the cache short and the timeout positive.
func (v *Vendoring) Validate() error {
	var errs []error
	if u, err := url.Parse(v.URL); v.URL != "" && (err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())))) {
		errs = append(errs, errors.New("VENDORING_URL must be a plain https URL, or http on localhost"))
	}
	if v.Audience == "" {
		errs = append(errs, errors.New("VENDORING_AUDIENCE must not be empty"))
	}
	if v.Issuer == "" {
		errs = append(errs, errors.New("VENDORING_ISSUER must not be empty"))
	}
	if v.CacheTTL < 0 || v.CacheTTL > time.Minute {
		errs = append(errs, errors.New("VENDORING_VENUE_CACHE_TTL must be between 0 and 1m"))
	}
	if v.Timeout <= 0 {
		errs = append(errs, errors.New("VENDORING_TIMEOUT must be positive"))
	}
	return errors.Join(errs...)
}

// Routing holds the issuer the routing service's own tokens carry, which only the account lookup route accepts.
type Routing struct {
	Issuer string `env:"ROUTING_ISSUER" envDefault:"ultrafinance-routing-service"`
}

// Validate checks the routing issuer is set.
func (r *Routing) Validate() error {
	if r.Issuer == "" {
		return errors.New("ROUTING_ISSUER must not be empty")
	}
	return nil
}

// isHTTPS reports whether raw is an https URL with a host.
func isHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}
