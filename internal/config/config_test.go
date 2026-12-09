// Checks the settings refuse bad values: plain http provider addresses, a half-given Privy key, unknown networks, short
// secrets, negative start blocks, unsupported price sources, bad anchor buckets or trading defaults, and mainnet without
// a bucket, Redis or wallet policies or pointed at testnet hosts. Also that migrate needs only database settings and
// staff tokens default to EdDSA and ES256, with RS256 only when listed.

package config

import (
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/caarlos0/env/v11"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// TestSectionsRefuseBadValues checks each section's own rules.
func TestSectionsRefuseBadValues(t *testing.T) {
	require.Error(t, (&Privy{BaseURL: "http://api.privy.io"}).Validate())
	require.Error(t, (&Privy{BaseURL: "https://api.privy.io", AuthorizationKey: "k"}).Validate())
	require.NoError(t, (&Privy{BaseURL: "https://api.privy.io"}).Validate())
	require.Error(t, (&Deployment{Network: "devnet"}).Validate())
	require.NoError(t, (&Deployment{Network: NetworkMainnet}).Validate())
	require.Error(t, (&Hyperliquid{APIURL: "http://x"}).Validate())
	require.Error(t, (&Secrets{IdempotencyKey: "short"}).Validate())
	long := "0123456789abcdef0123456789abcdef"
	require.Error(t, (&Secrets{IdempotencyKey: long, SquadsCreateKey: "short"}).Validate())
	require.NoError(t, (&Secrets{IdempotencyKey: long, SquadsCreateKey: long}).Validate())
	require.Error(t, (&Hyperliquid{APIURL: "https://x", FallbackURLs: []string{"http://y"}, Timeout: 1}).Validate())
	chains := Chains{
		ReaderInterval: 1, ReconcileEvery: 1, FloatCheckEvery: 1, WorkerEvery: 1, WorkerMaxBackoff: 1, WorkerAlertAfter: 1, WorkBackoffMax: time.Minute,
		IntentCheckEvery: 1, IntentStaleAfter: 1, IntentStuckAfter: 2, HousekeepingEvery: 1, SettlementEvery: 1, ReferralEvery: 1, OpenInterestEvery: 1,
	}
	require.Error(t, chains.Validate())
	chains.Solana.RPCURL = "https://api.devnet.solana.com"
	require.NoError(t, chains.Validate())
	chains.IntentStuckAfter = 1
	require.Error(t, chains.Validate())
	chains.IntentStuckAfter = 2
	chains.BaseStartBlock = -1
	require.Error(t, chains.Validate())
	require.Error(t, (&Prices{Source: "coingecko"}).Validate())
	require.NoError(t, (&Prices{}).Validate())
	require.Error(t, (&Prices{FeeMarginBps: -1}).Validate())
	require.NoError(t, (&Anchor{RetentionYears: 10}).Validate())
	require.Error(t, (&Anchor{Region: "eu-west-1"}).Validate())
	require.Error(t, (&Anchor{Bucket: "b", Region: "eu-west-1", RetentionYears: 10}).Validate())
	require.Error(t, (&Anchor{Bucket: "b", Region: "eu-west-1", KMSKeyID: "k"}).Validate())
	require.Error(t, (&Anchor{Bucket: "b", Region: "eu-west-1", KMSKeyID: "k", RetentionYears: 10, AccessKeyID: "a"}).Validate())
	require.NoError(t, (&Anchor{Bucket: "b", Region: "eu-west-1", KMSKeyID: "k", RetentionYears: 10}).Validate())
	require.Error(t, (&Anchor{Bucket: "b", Region: "eu-west-1", KMSKeyID: "k", RetentionYears: 10, Endpoint: "http://minio:9000"}).Validate())
	require.NoError(t, (&Anchor{Bucket: "b", Region: "auto", KMSKeyID: "k", RetentionYears: 10, Endpoint: "https://x.r2.cloudflarestorage.com"}).Validate())
}

// TestMainnetNeedsAnchor checks mainnet refuses to start without a checkpoint bucket and testnet does not.
func TestMainnetNeedsAnchor(t *testing.T) {
	require.ErrorContains(t, Config{Deployment: Deployment{Network: NetworkMainnet}}.checkMainnetAnchor(), "ANCHOR_S3_BUCKET")
	require.NoError(t, Config{Deployment: Deployment{Network: NetworkTestnet}}.checkMainnetAnchor())
	require.NoError(t, Config{Deployment: Deployment{Network: NetworkMainnet}, Anchor: Anchor{Bucket: "b"}}.checkMainnetAnchor())
}

// TestTradingDefaults checks the trade signing defaults load and out-of-range ones are refused.
func TestTradingDefaults(t *testing.T) {
	var tr Trading
	require.NoError(t, env.Parse(&tr))
	require.NoError(t, tr.Validate())
	require.Equal(t, 500, tr.PriceBandBps)
	require.Equal(t, 10*time.Second, tr.PolicyTTL)
	for _, bad := range []Trading{
		{PriceBandBps: 0, SignRPS: 1, SignBurst: 1, MarketTTL: time.Second},
		{PriceBandBps: 5001, SignRPS: 1, SignBurst: 1, MarketTTL: time.Second},
		{PriceBandBps: 500, SignRPS: 0, SignBurst: 1, MarketTTL: time.Second},
		{PriceBandBps: 500, SignRPS: 1, SignBurst: 0, MarketTTL: time.Second},
		{PriceBandBps: 500, SignRPS: 1, SignBurst: 1, MarketTTL: 2 * time.Minute},
	} {
		require.Error(t, bad.Validate(), "%+v", bad)
	}
	require.Equal(t, 100, tr.BuilderMaxFee)
	for _, change := range []func(*Trading){
		func(t *Trading) { t.PolicyTTL = -time.Second },
		func(t *Trading) { t.PolicyTTL = 2 * time.Minute },
		func(t *Trading) { t.BuilderMaxFee = 0 },
		func(t *Trading) { t.BuilderMaxFee = 101 },
		func(t *Trading) { t.BuilderApprovalEvery = 0 },
		func(t *Trading) { t.BuilderClaimEvery = 0 },
		func(t *Trading) { t.BuilderClaimMinUSDC = "-1" },
		func(t *Trading) { t.BuilderClaimMinUSDC = "lots" },
		func(t *Trading) { t.PhoenixOnboarder = "not-a-key" },
	} {
		bad := tr
		change(&bad)
		require.Error(t, bad.Validate(), "%+v", bad)
	}
	require.True(t, tr.Onboarder().IsZero(), "no onboarder by default")
	good := tr
	good.PhoenixOnboarder = "Stake11111111111111111111111111111111111111"
	require.NoError(t, good.Validate())
	require.Equal(t, good.PhoenixOnboarder, good.Onboarder().String())

	programs, err := tr.SolanaPrograms()
	require.NoError(t, err)
	require.Equal(t, "3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp", programs["jupiter_pm"][0].String())
	coSigners, err := tr.SolanaCoSigners()
	require.NoError(t, err)
	require.Equal(t, "AJooF3xRkSx1PUC5Y9dNZHy9LMHcx5xKhPxj4iW4jepf", coSigners["jupiter_pm"][0].String(), "Jupiter's authority is pinned by default")
	require.Contains(t, coSigners, "world", "World takes its Lander's signature")
	require.Empty(t, coSigners["world"], "no Lander key is pinned by default, so World refuses every co-signer")
	require.NotContains(t, coSigners, "jupiter", "a swap carries no co-signer")
	for _, change := range []func(*Trading){
		func(t *Trading) { t.JupiterPMPrograms = nil },
		func(t *Trading) { t.WorldCoSigners = []string{"not-a-key"} },
	} {
		bad := tr
		change(&bad)
		require.Error(t, bad.Validate(), "%+v", bad)
	}
}

// TestVendoringSettings checks the vendoring address, cache, timeout and issuer settings, and the signing key pairing.
func TestVendoringSettings(t *testing.T) {
	var v Vendoring
	require.NoError(t, env.Parse(&v))
	require.NoError(t, v.Validate())
	require.False(t, v.Enabled(), "off by default, so prediction buys are refused")
	require.Equal(t, "ultrafinance-vendoring-service", v.Issuer)
	for _, raw := range []string{"https://vendoring.internal", "http://localhost:8081", "http://127.0.0.1:8081"} {
		good := v
		good.URL = raw
		require.NoError(t, good.Validate(), raw)
	}
	for _, change := range []func(*Vendoring){
		func(v *Vendoring) { v.URL = "http://vendoring.internal" },
		func(v *Vendoring) { v.URL = "https://user:pw@vendoring.internal" },
		func(v *Vendoring) { v.URL = "https://vendoring.internal?x=1" },
		func(v *Vendoring) { v.Audience = "" },
		func(v *Vendoring) { v.Issuer = "" },
		func(v *Vendoring) { v.CacheTTL = 2 * time.Minute },
		func(v *Vendoring) { v.Timeout = 0 },
	} {
		bad := v
		change(&bad)
		require.Error(t, bad.Validate(), "%+v", bad)
	}
	require.ErrorContains(t, (&Auth{Audience: "wallet", SigningKey: "k"}).Validate(), "AUTH_SIGNING_KEY_ID")
}

// TestRoutingSettings checks the routing issuer defaults to the routing service's name and may not be empty.
func TestRoutingSettings(t *testing.T) {
	var r Routing
	require.NoError(t, env.Parse(&r))
	require.NoError(t, r.Validate())
	require.Equal(t, "ultrafinance-routing-service", r.Issuer)
	require.ErrorContains(t, (&Routing{}).Validate(), "ROUTING_ISSUER")
}

// TestMainnetNeedsRedis checks mainnet refuses to start without Redis for shared rate limits and testnet does not.
func TestMainnetNeedsRedis(t *testing.T) {
	require.ErrorContains(t, Config{Deployment: Deployment{Network: NetworkMainnet}}.checkMainnetRedis(), "REDIS_BUSINESS_ADDRS")
	require.NoError(t, Config{Deployment: Deployment{Network: NetworkTestnet}}.checkMainnetRedis())
	require.NoError(t, Config{Deployment: Deployment{Network: NetworkMainnet}, Redis: Redis{Addrs: []string{"r:6379"}}}.checkMainnetRedis())
}

// TestBusinessRedisNames checks the business Redis is read from REDIS_BUSINESS_*, the old REDIS_* names still work
// with a warning naming both, and the two set to different values stop startup.
func TestBusinessRedisNames(t *testing.T) {
	t.Run("new name", func(t *testing.T) {
		t.Setenv("REDIS_BUSINESS_ADDRS", "new:6379,new2:6379")
		r, err := loadRedis()
		require.NoError(t, err)
		require.Equal(t, []string{"new:6379", "new2:6379"}, r.Addrs)
		require.Empty(t, r.Warnings)
	})
	t.Run("old name with a warning", func(t *testing.T) {
		t.Setenv("REDIS_ADDRS", "old:6379")
		t.Setenv("REDIS_DB", "3")
		r, err := loadRedis()
		require.NoError(t, err)
		require.Equal(t, []string{"old:6379"}, r.Addrs)
		require.Equal(t, 3, r.DB)
		require.Len(t, r.Warnings, 2)
		require.Contains(t, r.Warnings[0], "REDIS_ADDRS")
		require.Contains(t, r.Warnings[0], "REDIS_BUSINESS_ADDRS")
	})
	t.Run("conflict", func(t *testing.T) {
		t.Setenv("REDIS_ADDRS", "old:6379")
		t.Setenv("REDIS_BUSINESS_ADDRS", "new:6379")
		_, err := loadRedis()
		require.ErrorContains(t, err, "REDIS_ADDRS and REDIS_BUSINESS_ADDRS are both set and differ")
	})
}

// TestMainnetNeedsPolicies checks mainnet refuses customer wallets or deposit chains without a Privy policy.
func TestMainnetNeedsPolicies(t *testing.T) {
	main := Deployment{Network: NetworkMainnet}
	err := Config{Deployment: main, Privy: Privy{DepositChains: []string{"base", "solana"}, DepositPolicyIDs: map[string]string{"base": "p"}}}.checkMainnetPolicies()
	require.ErrorContains(t, err, "PRIVY_CUSTOMER_WALLET_POLICY_ID")
	require.ErrorContains(t, err, "policy for solana")
	require.NotContains(t, err.Error(), "policy for base")
	require.NoError(t, Config{Deployment: Deployment{Network: NetworkTestnet}}.checkMainnetPolicies())
	ok := Privy{CustomerPolicyID: "c", DepositChains: []string{"base"}, DepositPolicyIDs: map[string]string{"base": "p"}}
	require.NoError(t, Config{Deployment: main, Privy: ok}.checkMainnetPolicies())
}

// mainnetEndpoints returns a mainnet config whose Circle, chain RPC and Hyperliquid addresses are all mainnet hosts.
func mainnetEndpoints() Config {
	return Config{
		Deployment: Deployment{Network: NetworkMainnet},
		CCTP:       CCTP{IrisURL: "https://iris-api.circle.com"},
		Chains:     Chains{BaseRPCURL: "https://mainnet.base.org", HyperEVMRPCURL: "https://rpc.hyperliquid.xyz/evm", Solana: solana.Config{RPCURL: "https://api.mainnet-beta.solana.com"}},
		Hyperliquid: Hyperliquid{APIURL: "https://api.hyperliquid.xyz", Venue: hyperliquid.Config{
			MainnetHosts: []string{"api.hyperliquid.xyz"}, TestnetHosts: []string{"api.hyperliquid-testnet.xyz"},
		}},
	}
}

// TestMainnetRefusesTestnetEndpoints checks mainnet refuses a sandbox Circle service, a testnet chain RPC or a Hyperliquid API off its mainnet hosts, and testnet allows them.
func TestMainnetRefusesTestnetEndpoints(t *testing.T) {
	require.NoError(t, mainnetEndpoints().checkMainnetEndpoints())
	cases := map[string]func(c *Config){
		"CCTP_IRIS_URL":                    func(c *Config) { c.CCTP.IrisURL = "https://iris-api-sandbox.circle.com" },
		"BASE_RPC_URL":                     func(c *Config) { c.Chains.BaseRPCURL = "https://base-sepolia.g.alchemy.com/v2/key" },
		"HYPEREVM_RPC_URL":                 func(c *Config) { c.Chains.HyperEVMRPCURL = "https://rpc.hyperliquid-testnet.xyz/evm" },
		"SOLANA_RPC_URL":                   func(c *Config) { c.Chains.Solana.RPCURL = "https://api.devnet.solana.com" },
		"HYPERLIQUID_API_URL":              func(c *Config) { c.Hyperliquid.APIURL = "https://api.hyperliquid-testnet.xyz" },
		"HYPERLIQUID_WALLET_FALLBACK_URLS": func(c *Config) { c.Hyperliquid.FallbackURLs = []string{"https://api.hyperliquid-testnet.xyz"} },
		"HYPERLIQUID_MAINNET_HOSTS":        func(c *Config) { c.Hyperliquid.APIURL = "https://hl.example.com" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := mainnetEndpoints()
			change(&cfg)
			err := cfg.checkMainnetEndpoints()
			require.ErrorContains(t, err, name)
			require.NotContains(t, err.Error(), "key")
			cfg.Deployment.Network = NetworkTestnet
			require.NoError(t, cfg.checkMainnetEndpoints())
		})
	}
}

// TestLoadDatabaseNeedsOnlyDatabase checks that migrations can load settings with just the database variables.
func TestLoadDatabaseNeedsOnlyDatabase(t *testing.T) {
	t.Setenv("POSTGRES_HOST", "localhost")
	t.Setenv("POSTGRES_USER", "u")
	t.Setenv("POSTGRES_DB", "d")
	_, err := LoadDatabase()
	require.ErrorContains(t, err, "MIGRATE_POSTGRES_USER")
	t.Setenv("MIGRATE_POSTGRES_USER", "owner")
	cfg, err := LoadDatabase()
	require.NoError(t, err)
	require.Equal(t, "owner", cfg.Migrate.User)
	require.Equal(t, "ultrafinance-wallet-service", cfg.Server.ServiceName)
}

// TestIdempotencyLockOutlivesRequest checks a retry key's lock must last longer than the longest request.
func TestIdempotencyLockOutlivesRequest(t *testing.T) {
	var s Server
	require.NoError(t, env.Parse(&s))
	require.NoError(t, s.Validate())
	s.IdempotencyLock = s.RequestTimeout
	require.ErrorContains(t, s.Validate(), "IDEMPOTENCY_LOCK")
}

// TestCustomerSOLFloatDefault checks customer Solana wallets are topped up to 0.01 SOL unless set otherwise.
func TestCustomerSOLFloatDefault(t *testing.T) {
	var c Chains
	require.NoError(t, env.ParseWithOptions(&c, env.Options{Environment: map[string]string{"BASE_RPC_URL": "https://base"}}))
	require.Equal(t, uint64(10_000_000), c.CustomerSOLFloat)
}

// TestStaffAlgorithms checks staff tokens default to EdDSA and ES256, RS256 can be turned on for the staff issuer only, and unsafe methods are refused.
func TestStaffAlgorithms(t *testing.T) {
	environ := map[string]string{
		"AUTH_STAFF_ISSUER":    "ultrafinance-dev-staff",
		"AUTH_STAFF_JWKS_URL":  "http://localhost:8090/.well-known/jwks.json",
		"AUTH_SERVICE_ISSUERS": "ultrafinance-routing-service=http://localhost:8080/.well-known/jwks.json",
	}
	var a Auth
	require.NoError(t, env.ParseWithOptions(&a, env.Options{Environment: environ}))
	require.NoError(t, a.Validate())
	require.Equal(t, []string{"EdDSA", "ES256"}, a.StaffAlgorithms)

	environ["AUTH_STAFF_ISSUER"] = "stytch.com/project-live-00000000-0000-0000-0000-000000000000"
	environ["AUTH_STAFF_JWKS_URL"] = "https://api.stytch.com/v1/b2b/sessions/jwks/project-live-00000000-0000-0000-0000-000000000000"
	environ["AUTH_STAFF_ALGORITHMS"] = "RS256"
	environ["AUTH_STAFF_AUDIENCE"] = "project-live-00000000-0000-0000-0000-000000000000"
	a = Auth{}
	require.NoError(t, env.ParseWithOptions(&a, env.Options{Environment: environ}))
	require.NoError(t, a.Validate())
	issuers := a.Issuers()
	require.Equal(t, []string{"RS256"}, issuers[0].AllowedAlgs)
	require.Equal(t, "project-live-00000000-0000-0000-0000-000000000000", issuers[0].Audience)
	require.Equal(t, "ultrafinance-wallet-service", a.Audience)
	require.Equal(t, auth.Service, issuers[1].Kind)
	require.Empty(t, issuers[1].AllowedAlgs)
	_, err := auth.NewJWKSFetcher(issuers...)
	require.NoError(t, err)

	for _, bad := range [][]string{{"HS256"}, {"none"}, {"RS512"}, {"ES256", "XX1"}} {
		a.StaffAlgorithms = bad
		require.ErrorContains(t, a.Validate(), "AUTH_STAFF_ALGORITHMS", bad)
	}
}
