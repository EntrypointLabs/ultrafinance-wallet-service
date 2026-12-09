# Go-live checklist

Work through this in order for each environment: sandbox (testnet) first, then mainnet. Each step names the setting or route that does it. `README.md` explains how each part works, and `cmd/walletsmoke/RUNBOOK.md` walks the same setup on testnet with a smoke run at the end.

## 1. Database and logins

1. Use one Postgres 18 database for both services.
2. Create four logins. Never give a runtime login more than it needs:

   | Login | Setting | Member of | Used by |
   | --- | --- | --- | --- |
   | migrator | `MIGRATE_POSTGRES_USER` / `MIGRATE_POSTGRES_PASSWORD` | may create roles and change owners | `wallet migrate` only |
   | runtime | `POSTGRES_USER` / `POSTGRES_PASSWORD` | `uf_app` only | the wallet service |
   | platform | `POSTGRES_PLATFORM_USER` / `POSTGRES_PLATFORM_PASSWORD` | `uf_platform` | staff routes and platform workers |
   | reconciler | `POSTGRES_RECONCILER_USER` / `POSTGRES_RECONCILER_PASSWORD` | `uf_reconciler` | reconciliation and `verify-checkpoints` |

   The server refuses to start if the runtime login is a superuser, owns any table, or is a member of `ledger_owner` or `uf_platform`.
3. Migrate in order:
   1. vendoring `migrate`;
   2. wallet `migrate`, with the right `CHAIN_NETWORK`. This also seeds that network's chains and assets, and refuses an existing asset row whose decimals differ (for example HyperCore USDC stored at 8 instead of 6). Never migrate one database with both networks.

   Both commands take a Postgres advisory lock, so running them from several pods is safe. The full release order is vendoring `migrate`, wallet `migrate`, the wallet, `routing migrate` (routing's own database), then routing (section 9).

   Each service has one migration file, its initial schema. Check each is in its migration table (`bun_migrations` for vendoring, `wallet_bun_migrations` for the wallet, `bun_migrations` in routing's own database) before starting the services:

   | Service | File |
   | --- | --- |
   | vendoring | `20261203000000_initial_schema` |
   | wallet | `20261204000000_initial_schema` |
   | routing | `20261206000000_idempotency_key_and_limit_counter` |

   The wallet's schema reads and grants on tables vendoring's schema creates (`limit_counter` and `idempotency_key` among them), so vendoring must finish first.
4. Point `verify-checkpoints` at a read replica.

## 2. Secrets and settings

Fill `.env` from `.env.example`. Keep every secret in the platform's secret store, never in the database or an image. The secrets are:
- `PRIVY_APP_SECRET`;
- `PRIVY_AUTHORIZATION_PRIVATE_KEY`;
- `SQUADS_CREATE_KEY_SECRET` (32 bytes or more; losing it loses the Squads create key);
- `IDEMPOTENCY_HMAC_KEY`;
- `RESEND_API_KEY`;
- the database passwords.

Then set:
- **Network:** `CHAIN_NETWORK=mainnet`, and on vendoring `APP_ENV=production`. On mainnet the wallet refuses to start without `REDIS_BUSINESS_ADDRS`, `ANCHOR_S3_BUCKET`, `PRIVY_CUSTOMER_WALLET_POLICY_ID` and `PRIVY_DEPOSIT_POLICY_IDS`, and refuses `CCTP_IRIS_URL`, `BASE_RPC_URL`, `HYPEREVM_RPC_URL`, `SOLANA_RPC_URL` or a Hyperliquid API address on a testnet or sandbox host (one with a `sepolia`, `devnet`, `testnet` or `sandbox` label) or a Hyperliquid API host outside `HYPERLIQUID_MAINNET_HOSTS`. Vendoring in production refuses to start without `REDIS_BUSINESS_ADDRS` and `RESEND_API_KEY`.
- **RPCs:** `BASE_RPC_URL`, `SOLANA_RPC_URL`, `HYPEREVM_RPC_URL` (needed to follow HyperCore → Base/Solana withdrawals), and `HYPERLIQUID_API_URL`. Set `BASE_START_BLOCK`, `SOLANA_START_SLOT`, `HYPEREVM_START_BLOCK` and `HYPERCORE_START_MS` to just before the first wallet was created.
- **Retry timing:** `IDEMPOTENCY_LOCK` must be greater than `REQUEST_TIMEOUT`. On vendoring, `WEBHOOK_LEASE` must be at least twice `WEBHOOK_TIMEOUT`.
- **Staff alerts:** set `STAFF_ALERT_EMAIL` to a monitored inbox or a pager address. Every alert code below lands there.

## 3. Redis

One Redis (or cluster) shared by every replica of both services, set with `REDIS_BUSINESS_ADDRS` and, if needed, `REDIS_BUSINESS_USERNAME`, `REDIS_BUSINESS_PASSWORD`, `REDIS_BUSINESS_DB` and `REDIS_BUSINESS_TLS` (the names the routing service uses too). The old `REDIS_ADDRS`, `REDIS_USERNAME` and so on are still read when the new name is unset, with a warning at startup naming both; a service with an old and a new name set to different values refuses to start, so rename them and drop the old ones. It holds:
- the rate limits, so every replica draws from one allowance;
- the per-app trade-signing rate;
- the failed sign-in lockouts.

Postgres stays the source of truth. If Redis goes down every replica counts in the shared `limit_counter` table instead, `/healthz` answers `"status":"degraded"` and an error is logged about once a minute; if Postgres fails too the request is refused with 503, never let through. Retry keys and vendoring's sign-in counters live in Postgres (`idempotency_record`, `idempotency_key`) and do not need Redis.

## 4. S3 bucket for ledger and signature fingerprints

1. Create the bucket with Object Lock and versioning on, and a default retention in COMPLIANCE mode.
2. Create the KMS key.
3. Apply the bucket policy and the writer role from `README.md` → *Ledger checkpoint anchoring*.
4. Set `ANCHOR_S3_BUCKET`, `ANCHOR_S3_REGION` and `ANCHOR_S3_PREFIX`, plus `ANCHOR_S3_KMS_KEY_ID` as the **full key ARN**. The bucket policy matches the ARN exactly, so an alias or bare key id makes every write fail.
5. Prefer the task role and leave the access-key settings empty. `ANCHOR_S3_ENDPOINT` is only for R2 or MinIO, and must be https.
6. Startup refuses a bucket without versioning, Object Lock and COMPLIANCE retention.
7. Run `wallet verify-checkpoints` once after the first housekeeping pass; it checks the ledger and the signature record chains.

## 5. Privy

1. Create the Privy app and an authorization key. Set `PRIVY_APP_ID`, `PRIVY_APP_SECRET`, `PRIVY_AUTHORIZATION_PRIVATE_KEY` and `PRIVY_AUTHORIZATION_KEY_ID`.
2. Create these condition sets in Privy and put their ids in settings. The service fills them; never edit them by hand.
   - `PRIVY_TILL_PAYOUT_CONDITION_SET_IDS=base=<id>,solana=<id>`: matured payout destinations, which the allowlist worker adds. Till payouts stay held until this is set.
   - `PRIVY_HYPERCORE_TILL_CONDITION_SET_ID`: customer HyperCore accounts the HyperCore till may usdSend to.
3. Create the policies you write by hand and set their ids:
   - **Customer wallets** (`PRIVY_CUSTOMER_WALLET_POLICY_ID`): render `privy.CustomerWalletPolicy` and create it in Privy. It allows Hyperliquid trading typed data (chainId 1337, source `a` on mainnet) and usdSend to our HyperCore till. It denies Withdraw, ApproveAgent, SpotSend, SendAsset and SendToEvmWithData. Once the builder wallet exists (section 6), render it again with `Builder` set to the builder's address and `BuilderMaxFeeRate` set to `hyperliquid.FeeRatePercent(BUILDER_MAX_FEE_TENTH_BPS)` (`"0.1%"` for the default 100) and update the policy: that adds the one ApproveBuilderFee the customer wallets may sign, our builder at exactly that rate. Without it, approvals are refused by Privy and no order carries a business fee.
   - **Deposit addresses** (`PRIVY_DEPOSIT_POLICY_IDS=base=<id>,solana=<id>`): USDC transfers to that chain's reserve only, since sweeps go there.

   On mainnet the service refuses to start without the customer policy and a deposit policy for every chain in `DEPOSIT_CHAINS`. On testnet a missing id creates wallets with no policy at all.
4. Till and gas wallet policies are built and attached by platform setup (section 6, step 4). Know what each one allows:
   - **Base till:**
     - USDC to the payout condition set and the reserve, under `max_per_transfer` and a 24-hour cap;
     - the reserve pull, only to the till itself;
     - one unlimited approval of TokenMessengerV2;
     - CCTP burns pinned to our tills by domain, mint recipient, destination caller and hook, with their own 24-hour caps;
     - receiving CCTP mints from MessageTransmitterV2;
     - a **0 ETH send to the till itself**, used only to fill a stuck nonce. Privy cannot see calldata on this send, so the signer refuses any self-send that carries data.
   - **Solana till:** USDC transfer-checked to allowed token accounts under the cap, plus the helper programs. Circle's TokenMessengerMinter is refused unless `PRIVY_SOLANA_TILL_CCTP_BURNS=true`. With it on, Privy no longer limits where a Solana burn goes, and the code check (instructions, our tills only, caps under lock) is the only control.
   - **HyperCore till:** usdSend to the customer condition set, and `sendToEvmWithData` pinned to our Base and Solana tills. Privy cannot cap these amounts; the code check holds them to the float-rule caps.
   - **Builder wallet** (`privy.BuilderHyperCorePolicy`): Hyperliquid L1 actions only (chainId 1337, the network's source), which the signer narrows to the one claimRewards it built; every user-signed action, ApproveBuilderFee included, is denied. Its one other rule allows usdSend to our HyperCore tills (every till on `hypercore` that is not retired), which the service names itself: a request that passes `recipients` is refused. The signer narrows that to a staff sweep's exact send (section "Business trading fees"). Apply the builder's policy after the HyperCore till exists, and apply it again whenever a HyperCore till is added or retired.
   - **Gas wallets:** pay fees only. The Solana gas wallet may only be fee payer for our programs' instructions, never the system program.
5. Test every policy in the Privy sandbox before mainnet: one allowed and one refused request each. In particular, confirm whether a policy with zero rules refuses everything.

## 6. Platform setup (staff, in this order)

All under `/admin/v1/platform`, with an `Idempotency-Key`. The RUNBOOK has the request bodies.

1. **Reserves.** Create one per chain (Base Safe, Solana Squads) with the three signers and threshold 2. The signers deploy it; then `activate`, which reads owners and threshold back from the chain.
2. **Tills, gas wallets and the builder:**
   - tills on `base`, `solana` and `hypercore`;
   - gas wallets on `base` and `hyperevm`;
   - one `builder` wallet on `hypercore` (role `builder`; it is refused on any other chain, and only one may exist). Before any business sets a trading fee, fund it with **at least 100 USDC in its perps account**, in standard account mode: Hyperliquid accepts a builder only while it holds that much. Create it after the HyperCore till, apply its policy (step 4) with no recipients (the policy names the HyperCore till itself), then update the customer wallet policy as section 5 says.
3. **Native coin for fees.** Fund each till and gas wallet before applying its policy, because the Base till's CCTP approval is sent when its policy is applied.
4. **Policies.** Apply the HyperCore and Solana tills first: CCTP routes may only name tills that already exist. Then apply the Base till with `cctp_destinations` and `daily_cap`. Applying the Base policy approves TokenMessengerV2 once. A wallet becomes `active` only when its policy is applied.
5. **Spending limits.** Create them from each reserve to its till. Two signers approve the reserve transaction, then `sync` until the limit is `active`.
6. **Float rules.** Create one per till and asset:
   - `source_wallet_id` (the reserve; for the HyperCore till, the Base till);
   - `low_water`, `target`, and `high_water`, the ceiling above which surplus goes back to the reserve;
   - `max_per_transfer` and `max_per_day`.

   A till without a float rule cannot send. Each till's Privy allowlist must include its reserve, or the ceiling sweep is refused.
7. **Equity.** Book the reserves' opening USDC with `POST /admin/v1/ledger/equity-contributions`.

## 7. Service tokens and scopes

| Caller | Service-token scopes |
| --- | --- |
| Routing service | `wallet:read`, `hyperliquid:sign`, `solana:sign` (no other caller may hold `hyperliquid:sign` or `solana:sign`); with `wallet:read` and its issuer `ROUTING_ISSUER` it may also call `GET /internal/v1/apps/{app_id}/accounts/{address}`, and no other business route |
| Vendoring service | `wallet:read` (payouts, payout destinations, referral rewards, treasury) and `wallet:write` (add or remove a payout destination, which API keys may not; cancel or mark paid a referral reward); those routes also need the token's issuer to be `VENDORING_ISSUER`, so no other service may call them |
| Other internal callers | `wallet:read`, and `wallet:write` only if they write |

The wallet calls vendoring too, for each business's prediction venue switches: its tokens carry `vendoring:read` for the audience `VENDORING_AUDIENCE`.

Register each issuer in `AUTH_SERVICE_ISSUERS` with its JWKS URL and audience. Set the staff issuer (the Stytch staff project, section 14) in `AUTH_STAFF_ISSUER` / `AUTH_STAFF_JWKS_URL` / `AUTH_STAFF_AUDIENCE` / `AUTH_STAFF_ALGORITHMS`. Staff must be active `platform_user` rows, found by `subject` = the token's `sub`, with the right role:
- admin or risk to cancel payouts, change trading limits or pause wallets;
- admin to retry returns.

Business API keys need a secret key with the wallet scopes, `referral:read` and `referral:write` included for referral rewards (the same two scopes cover the vendoring referral, code and fee routes). Publishable keys are refused on every wallet route.

## 8. Per-business trading limits

Trade signing follows each business's own settings:
- perps approved in `app_capability` and switched on in `app_product`;
- each market listed in `market`, with `symbol` set to the Hyperliquid coin name, and enabled in `app_market`;
- leverage caps from `market`, `app_capability`, `app_market` and `tier_limit`.

Defaults come from `TRADE_PRICE_BAND_BPS` (500, which is ±5%), `TRADE_SIGN_RPS` and `TRADE_SIGN_BURST`. Change one business with `PUT /admin/v1/apps/{app_id}/trading-limits`.

### Market catalog sync (vendoring)

Vendoring keeps `market` in step with routing's `GET /v1/{venue}/markets` for jupiter, phoenix, world and hyperliquid, so markets no longer need adding by hand:
- Service token: give vendoring an ML-DSA-65 key in `AUTH_SIGNING_KEY` / `AUTH_SIGNING_KEY_ID` (it then serves `/.well-known/jwks.json`), set `ROUTING_URL` (and `ROUTING_AUDIENCE` if routing's `AUTH_AUDIENCE` is not the default), and add `ultrafinance-vendoring-service=https://<vendoring>/.well-known/jwks.json` to routing's `AUTH_SERVICE_ISSUERS`. Routing's read routes need no scope. Without `ROUTING_URL` the sync is off.
- Settings: `MARKET_SYNC_VENUES`, `MARKET_SYNC_INTERVAL` (1m), `MARKET_SYNC_TIMEOUT` (15s per venue), `MARKET_SYNC_DELIST_AFTER` (3 missed successful syncs), `MARKET_SYNC_MAX_DELIST_PCT` (20), `MARKET_SYNC_STALE_AFTER` (15m, after which `/healthz` is `degraded`).
- One replica runs it at a time (Postgres advisory lock). A failing venue is left untouched and retried with backoff up to 10m. A staff `POST`/`PATCH` on a market makes it staff owned, and the sync then never changes its status or leverage. When a perps venue limit falls, app caps above it are lowered to it.
- Check `GET /admin/v1/markets/sync` after go-live; `POST /admin/v1/markets/sync` (with `Idempotency-Key`) runs it now, and `{"venue":"...","force":true}` lifts the mass delist guard for one run.

### Trusted networks and websites

Businesses set their app's trusted networks and websites in the console (vendoring `PUT .../apps/{app_id}/access`). The wallet checks them on every API key request through the shared kit verifier, so nothing is configured here. Make sure:
- `TRUSTED_PROXIES` names your load balancer on both services, or every request looks like it comes from the load balancer and trusted-network lists cannot work;
- vendoring's `CORS_ALLOWED_ORIGINS` lists only our own websites; business websites are added from their apps and publishable keys automatically.

The wallet accepts no publishable keys, so it answers no browser preflight.

### Rate limits, lockouts and the audit trail's caller

- Every request has its client address, `User-Agent` (cut to 512 bytes) and optional `X-UF-Device-Id` (letters, digits and `-_.:`, at most 128 characters; anything else is dropped) saved once by `middleware.ClientInfo`. Every audit event written during the request stores them in its erasable detail, which the chain digest covers.
- The address is only right when `TRUSTED_PROXIES` names the load balancer (its CIDRs). Without it every caller looks like the load balancer, so per-address limits, lockouts and the trail's addresses are all wrong. The load balancer must set `X-Forwarded-For` and replace, not append to, a value the client sent.
- Each group is rate limited by client address before sign-in and again by signed-in caller after it (`RATE_LIMIT_RPS`, `RATE_LIMIT_BURST`).
- Payout destinations, payouts, payout cancels, trading limits, reserve proposals and every platform setup write carry a second, tighter pair of limits, by address and by caller, named per kind of route so one never uses up another's allowance (`SENSITIVE_RATE_LIMIT_RPS`, default 0.2, and `SENSITIVE_RATE_LIMIT_BURST`, default 10).
- Every `401` counts as a failed sign-in against the client address and, when the bearer token names one, the API key id. Past `AUTH_LOCKOUT_IP_FAILURES` (50) or `AUTH_LOCKOUT_KEY_FAILURES` (10) inside `AUTH_LOCKOUT_WINDOW` (15m) the caller gets `429 locked_out` with `Retry-After`, the same answer whether or not the key or account exists. Counts live in Redis, so every replica agrees; if Redis is down each replica counts alone and logs it.
- Every `429` carries `Retry-After`. Failed sign-ins, lockouts and rate limit refusals are logged and written to the platform audit trail as `security.*` events, at most once per kind, route or key, and address per window, so an attacker cannot flood the trail.
- `cmd/wallet` has a test that walks every changing route and fails unless it writes a named audit event, is kept in the signature record (customer trade signing), or sits on a reviewed list with its reason.
- Every signature and every refusal to sign is in the append-only `signature_record`; staff read it at `GET /admin/v1/signatures`, businesses at `GET /v1/signatures`.

### Business trading fees

A business sets a perp fee in the vendoring console (`app_trading_fee`, tenths of a basis point, 0 to 100). Hyperliquid collects it as a builder fee for our one builder wallet:
- each customer's Hyperliquid account approves the builder once, at `BUILDER_MAX_FEE_TENTH_BPS` (default 100, Hyperliquid's perp maximum). The approval worker does this every `BUILDER_APPROVAL_EVERY` (1m) for activated accounts of businesses that have ever set a fee, signing with the customer's own Privy wallet. Keep the cap at or above every business's fee: an account approved below a business's fee charges nothing. Until an account is approved its orders carry no builder and no fee is collected;
- the trade signer makes every order carry exactly our builder and the customer's fee (the business's fee less any referee discount, rounded down), or none when the fee is 0, and refuses anything else with `422 builder_fee_mismatch`;
- settlement posts each fill's builder fee as `business_fee`: the customer's balance pays the business's `business_fee_revenue`, and the coins move from the customer's venue holding to the builder's;
- the builder claims its rewards every `BUILDER_CLAIM_EVERY` (24h) once at least `BUILDER_CLAIM_MIN_USDC` (1) is unclaimed. Reconciliation counts unclaimed rewards as part of the builder wallet, so the claim books nothing;
- an approval that fails five times in a row raises one `builder_approval_failing` alert a day per account; a builder fee seen in a fill with no builder wallet stalls that account's fills and alerts staff;
- **on mainnet the service refuses to start** while any business has a fee in force and no builder wallet is active; on testnet it only warns.

Hyperliquid lets one account keep at most 10 builder approvals at once; ours is one of them.

**Collected fees stay in the builder until staff sweep them (decided 2026-12-05).** Nothing moves them on its own; staff keep settling businesses as before. Each business's share is exact on the ledger (`business_fee_revenue`), and a business withdraws it through a normal payout, paid from the reserve and tills. The coins behind it sit in the builder wallet, so staff sweep the builder to the HyperCore till on a regular schedule, at least as often as fee revenue is paid out; otherwise the tills fund those payouts while the builder keeps growing. To sweep:
1. An admin calls `POST /admin/v1/builder/sweeps` with an `Idempotency-Key` and `{"amount": "<USDC base units>", "reason_code": "..."}`. There is no destination field: a sweep always goes to the one active HyperCore till (409 when there is not exactly one).
2. The request is refused with 422 when no builder wallet is active, when the ledger does not hold that much in the builder beyond the open sweeps, or when the builder's withdrawable balance on Hyperliquid, less the open sweeps and this one, would fall under 100 USDC. Sweeps are asked for one at a time across replicas, and repeating a key with the same body returns the same sweep (another body answers 409).
3. The movement worker sends it as a usdSend from the builder to the till, like every other HyperCore send (nonce, gate, landed check, `work_backoff`). The builder's signer check lets it sign only that send, to that till, for exactly that amount, and every signature is in `signature_record`.
4. When it lands, the ledger books a `builder_sweep` location move from the builder's wallet holding to the till's, so reconciliation stays matched. A refused send books nothing and frees the amount for the next sweep. Audit events: `builder_fee.sweep_requested`, `builder_fee.sweep_completed`, `builder_fee.sweep_failed`.
5. Any staff member follows sweeps at `GET /admin/v1/builder/sweeps` and `GET /admin/v1/builder/sweeps/{id}` (status `requested`, `in_progress`, `completed` or `failed`).

### Referral rewards

Businesses set their referral rules in the vendoring console; nothing is configured here except `REFERRAL_EVERY` (default 30s). Before a business switches the program on in auto payout mode:
- the referrer must be a customer we can fund: the pay worker provisions their wallet and HyperCore account like an allocation, and a first funding must be more than the 1 USDC activation fee, so a smaller first reward waits (in `work_backoff`) until the account has been funded once;
- the business's fee revenue and treasury must cover rewards; when they cannot, the business gets `referral.reward.unfunded` and staff a `referral_unfunded` alert, once per reward;
- a transfer that fails sends `allocation.failed` for its movement as any funding does, and the reward is retried under a new attempt; tell businesses that a reward's `movement_id` can change.

In business mode nothing moves through us: rewards are released with `referral.reward.due` and the business marks them paid.

## 9. Routing service

The routing service already signs through this service (its README, "Hyperliquid signing", has the details). Release the two together, in this order: vendoring migrations, wallet migrations, the wallet, routing's own migrations (`routing migrate`), then routing, all before any business saves a trading fee. A wallet without builder fees refuses every order that names a builder, and the new routing only adds one when the wallet's account lookup returns it, so this order never refuses a trade. Routing has its own Postgres database, separate from the business database this service and vendoring share. Its `POSTGRES_*` settings point at that database and its own user; it needs no access to the business database. `routing migrate` creates its `idempotency_key` and `limit_counter` tables there. Routing in `GIN_MODE=release` also refuses to start without `IDEMPOTENCY_HASH_KEY`; keep it in the secret store. To connect the two:

1. Give the routing service an ML-DSA-65 key in `AUTH_SIGNING_KEY` / `AUTH_SIGNING_KEY_ID` (`go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey ultrafinance-routing-service` prints both; store them in the secret store) and point its `WALLET_URL` here; set its `WALLET_AUDIENCE` to this service's `AUTH_AUDIENCE`.
2. Add `ultrafinance-routing-service=https://<routing>/.well-known/jwks.json` to this service's `AUTH_SERVICE_ISSUERS`. Its tokens carry `wallet:read`, `hyperliquid:sign` and `solana:sign`; no other service may be issued `hyperliquid:sign` or `solana:sign`.
3. It finds each account's business and customer with `GET /internal/v1/hyperliquid/accounts/{address}` (same scope), then signs with `POST /internal/v1/apps/{app_id}/customers/{id}/hyperliquid/sign`. It uses no agent keys and never signs a vault address.
4. An opening order while the account's leverage is above the cap answers `422 leverage_above_cap` with `X-Leverage-Asset` and `X-Leverage-Cap`; routing lowers the leverage to that cap and signs the order again. Other refusals: `422 trade_refused`, `423`, `429 rate_limited`, `503 market_data_unavailable`.
5. The account lookup also returns `builder` (`address`, `fee`) when the account's orders must carry a business fee. Routing puts it on every order as `builder: {b, f}`, keeping it for 30 seconds. When the fee changed in between, the sign route answers `422 builder_fee_mismatch` with `X-Builder-Address` and `X-Builder-Fee` (both absent when the order must carry none); routing puts that on and signs once more.
6. **Jupiter swap API.** Routing now swaps through Jupiter's Swap V2 router path (`GET /swap/v2/build`) by default, `JUPITER_SWAP_API=v2`, because Jupiter no longer maintains Swap V1. Routing assembles each swap from the instructions Jupiter returns, sizes its compute units with a dry run, signs it through this service and sends it through its own RPC; Jupiter never lands or holds anything. The swaps still call only the Jupiter v6 program `JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4`, so `SOLANA_VENUE_PROGRAMS_JUPITER` and the customer wallet policy need no change, and the platform fee still goes to the USDC account of routing's `JUPITER_FEE_OWNER`. If Swap V2 misbehaves in production, set `JUPITER_SWAP_API=v1` on routing and restart it to fall back to the deprecated Swap V1; that fallback is temporary and will be removed once V2 has run cleanly on mainnet.

## 10. Solana money path

Customers trade Jupiter (spot), Phoenix (perps), World and Jupiter prediction markets (`jupiter_pm`) from one Privy Solana wallet each, which the routing service has sign through `POST /internal/v1/apps/{app_id}/customers/{id}/solana/sign`. Do these steps in order, on devnet first, after sections 5 and 6.

1. **Migrations.** The Solana tables, ledger kinds and settlement streams are part of the wallet's initial schema (section 1, step 3); there is nothing extra to apply.
2. **Customer Solana wallet policy** (`PRIVY_CUSTOMER_SOLANA_WALLET_POLICY_ID`): render `privy.CustomerSolanaWalletPolicy` and create it in Privy. Give it:
   - `USDCMint`: the network's USDC mint;
   - `TillTokenAccounts`: the Solana till's USDC token account (its associated token account), listed inline. A condition set is refused, because a DENY rule cannot exclude one;
   - `VenuePrograms`: every program in `SOLANA_VENUE_PROGRAMS_JUPITER`, `SOLANA_VENUE_PROGRAMS_PHOENIX`, `SOLANA_VENUE_PROGRAMS_WORLD` and `SOLANA_VENUE_PROGRAMS_JUPITER_PM` (an existing policy must be updated to add the jupiter_pm program before its orders can be signed).

   It allows the venue programs with the compute budget, associated token and both token programs, and USDC TransferChecked back to the till. It denies a token Transfer or TransferChecked to any other account, and every Burn and CloseAccount. Privy applies a DENY before any ALLOW. Privy cannot read BurnChecked, SetAuthority, Approve or ApproveChecked, so the signer's own check is the only control on those. Set the id, then restart the wallet: customer Solana wallets made before the id is set have no policy.
3. **Solana till policy.** Apply it again with `POST /admin/v1/platform/wallets/{id}/policy` (an `Idempotency-Key`, the same recipients and caps as before). The new version adds the System transfer of at most `SOLANA_CUSTOMER_SOL_FLOAT_LAMPORTS` (the SOL float a customer's wallet needs for fees and rent) and the associated token program, which creates a customer's USDC account.
4. **Payout condition sets.** `PRIVY_TILL_PAYOUT_CONDITION_SET_IDS` must name the `solana` set as well as `base`, for example `base=<id>,solana=<id>`. Without it Solana till payouts stay held.
5. **Fund the Solana till** with USDC through its float rule (section 6, step 6) and with SOL by hand. Keep enough SOL for fees plus one `SOLANA_CUSTOMER_SOL_FLOAT_LAMPORTS` for every customer you expect to fund before the next top-up.
6. **Settings:**
   - `SOLANA_VENUE_PROGRAMS_JUPITER`, `SOLANA_VENUE_PROGRAMS_PHOENIX`, `SOLANA_VENUE_PROGRAMS_WORLD` and `SOLANA_VENUE_PROGRAMS_JUPITER_PM`: the programs each venue's transactions may call, comma-separated. Check the defaults against each venue's current program ids;
   - `SOLANA_VENUE_COSIGNERS_JUPITER_PM` (Jupiter's authority, `AJooF3xRkSx1PUC5Y9dNZHy9LMHcx5xKhPxj4iW4jepf`) and `SOLANA_VENUE_COSIGNERS_WORLD` (World's Lander key; no default, and empty lets no co-signer through, so every World order that carries the Lander is refused until its key is listed): the venue's own signers a prediction order may carry. Their signatures are kept, and the customer signs only its own slot. Pin the Lander key once World publishes it, and set routing's `WORLD_LANDER_SIGNERS` to the same key;
   - `VENDORING_URL` (vendoring's internal address), `VENDORING_AUDIENCE` (`ultrafinance-vendoring-service`), `VENDORING_VENUE_CACHE_TTL` (5s) and `VENDORING_TIMEOUT` (5s), with `AUTH_SIGNING_KEY` / `AUTH_SIGNING_KEY_ID`: before a World or `jupiter_pm` buy is signed the wallet reads the business's prediction venue switches from vendoring; unset or unreachable refuses every prediction buy with `503 prediction_venues_unavailable`. Sells (`notional_usdc` 0) are signed with the venue on or off and never read the switches, so customers can always exit;
   - `SOLANA_CUSTOMER_SOL_FLOAT_LAMPORTS` (10000000, which is 0.01 SOL);
   - `TRADE_MAX_ORDER_USDC` (100000): the most USDC one opening order may move, on every venue;
   - `TRADE_POLICY_CACHE_TTL` (10s, at most 1m): how long each replica reuses a business's trading policy (leverage caps, blocked countries and venue pins) read from `app_trading_policy`. A change saved in the console applies within this time; a failed read is never kept and refuses the order that needed it;
   - `TRADE_MAX_DAILY_TURNOVER_USDC` (1000000): the most USDC a customer's signed opening orders may move in 24 hours, on every venue together. Each order is checked, signed and recorded under a lock per customer, so orders sent at the same moment never pass it together; an order that cannot get the lock within a few seconds answers `429 rate_limited` with `Retry-After: 1`;
   - `PHOENIX_API_URL` (`https://perp-api.phoenix.trade`), which settlement reads Phoenix trade, collateral and funding history from, and reconciliation reads each customer's Phoenix collateral from. It must be https.
   - `JUPITER_API_KEY` (the same Jupiter key routing uses) and `JUPITER_PM_API_URL` (`https://api.jup.ag/prediction/v1`), which settlement reads each jupiter_pm account's prediction market history from. Without the key jupiter_pm orders are not settled and the service logs a warning at startup.

   Change the two caps for one business with `PUT /admin/v1/apps/{app_id}/trading-limits`.
7. **Routing service:** give its service token the `solana:sign` scope as well as `wallet:read` and `hyperliquid:sign`. No other caller may hold `solana:sign`.
8. **First small live test.** Use one test business and one customer, and keep every amount small:
   1. Fund the customer 5 USDC on Solana: `POST /v1/customers/{id}/allocations` with `{"amount": "5000000", "venue": "jupiter"}` and an `Idempotency-Key`. Wait for `allocation.completed`, and check that the customer's wallet holds 5 USDC and its SOL float.
   2. One Jupiter buy and one sell through routing (`POST /v1/jupiter/orders`), of about 1 USDC each, with routing on `JUPITER_SWAP_API=v2` (the default) and the test business's spot fee set so both carry a platform fee. Check both signatures are in `GET /admin/v1/signatures` with their `notional_usdc`, and that settlement books both. Because Swap V2 swaps are assembled by routing, also check on chain that each landed, that the user's USDC moved by no more than the order size on the buy, that `JUPITER_FEE_OWNER`'s USDC account received the fee on both (Jupiter's docs do not say whether the build quote's out amount is net of the fee; if it were not, routing would have refused the sell instead), and that the priority fee paid stays within routing's `JUPITER_MAX_PRIORITY_FEE_LAMPORTS`. If either fails, set `JUPITER_SWAP_API=v1`, restart routing and repeat this step.
   3. One World trade through routing (`POST /v1/world/orders`), of about 1 USDC, the same way.
   4. One small Phoenix limit order with both a take-profit and a stop-loss through routing (`POST /v1/phoenix/orders`), then one small market order with both. Routing sends each leg as its own `greaterTrigger`/`lessTrigger` (side = the leg's trade side, `orderKind` `limit` for the take-profit and `ioc` for the stop-loss, trigger and execution prices in ticks, the stop-loss exactly `PHOENIX_MAX_SLIPPAGE` past its trigger). These fields come from rise-public's request types only, so confirm Phoenix's server accepts them: both orders are signed and land, and the conditional orders on the trader account show the same kinds, triggers and execution ticks. Then cancel the legs and close the position.
   5. Defund what is left: `POST /v1/customers/{id}/deallocations` with the remaining USDC and `"venue": "jupiter"`. Check the USDC lands in the Solana till's token account.
   6. Reconcile: `POST /admin/v1/reconciliation/runs`, then `GET /admin/v1/reconciliation/runs/{id}`. It must show no mismatch for the customer's wallet, their Phoenix holding or the Solana till, nothing under `skipped` once settlement has caught up, and the ledger must still sum to zero.
   7. In the Privy sandbox first, and again here, check one refused request for each DENY rule: a token TransferChecked to an account that is not the till's, a Burn and a CloseAccount. Also send a Token-2022 TransferChecked to another account: Privy's docs name only the SPL Token program for these fields, so confirm it denies Token-2022 too before relying on it.

## 11. Checks still owed on testnet, before mainnet

Run `cmd/walletsmoke` end to end on testnet, then confirm each of these by hand. The ones that shape the code (the activation fee, Phoenix collateral decimals) are marked open in [docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md).

1. **Hyperliquid activation fee:** who pays the 1 USDC (the sender or the received amount)? Adjust the `activation_fee` booking in `internal/allocation` to match.
2. **The shape of usdSend in Hyperliquid's ledger updates:** field names, and whether the nonce is present. The reader matches our sends by `hl:<sender>:<nonce>` and falls back to the hash.
3. **HyperCore → Base withdrawal:** the worker finds the HyperEVM `MessageSent` burn by sender, amount, domain and recipient. Confirm the sender is the CoreDepositWallet or the USDC system address, and that Iris then forwards the mint. Every movement records its destination chain when it is created; a HyperCore withdrawal whose movement has none is refused at signing (`till_destination_chain`).
4. **HyperCore → Solana forwarding:** Circle's docs contradict themselves on whether it is supported.
5. **Iris `forwardState` values,** for forwarded mints.
6. **Privy policies:** from section 5, one allowed and one refused request per policy, including the 0 ETH self-send and a refused self-send with data, an ApproveBuilderFee for another builder or rate, and a builder usdSend to anything but the HyperCore till.
7. **Builder fees:**
   - that approveBuilderFee's `maxFeeRate` written as `"0.1%"` is accepted, and whether an account must be activated (funded) before it can approve;
   - that `maxBuilderFee` answers in tenths of a basis point;
   - that a fill's `fee` includes its `builderFee`, as settlement assumes;
   - that builder fees appear in the builder's `unclaimedRewards` (info `referral`) and that `claimRewards` moves them into its perps balance, and what that claim looks like in its ledger updates;
   - that an order naming the builder fails cleanly while the builder holds under 100 USDC;
   - that a staff sweep (`POST /admin/v1/builder/sweeps`) lands in the HyperCore till, that the chain reader links it to its leg, that Hyperliquid measures its 100 USDC builder minimum on a balance at least as large as the withdrawable balance the sweep check reads, and that the next reconciliation run shows no mismatch.
8. **Phoenix reconciliation:** that `/v1/trader/state` serves `collateral` per subaccount as decimal USDC (rise-public's fixture does), that `funding-history` lists every settled payment across all subaccounts, newest first, with an RFC 3339 `timestamp`, pages back past a year by cursor, and never lists two payments for one market and subaccount at the same time (settlement keys each payment by those three), and that a customer with one deposit, one closed trade and some funding reconciles with no mismatch once the `phoenix_funding` stream has booked the funding.

## 12. Before switching traffic on

- `go test -p 1 ./...` is green for kit, vendoring, wallet and routing against Postgres 18.
- `/readyz` is green on every replica, and `verify-checkpoints` passes.
- Reconciliation shows no open mismatch, and the ledger sums to zero.
- A staff alert arrives in the inbox: for example, pause and resume one test wallet.

**Known gaps:** gas is charged after the fact until the price service exists (`gas_charge_pending`), and staff top up gas wallets by hand.

## 13. Cryptography and quantum readiness

A large enough quantum computer would break today's public-key cryptography (RSA, elliptic curves such as P-256, secp256k1 and Ed25519). It would not break symmetric encryption or hashes. Two risks matter: traffic recorded now and decrypted later, and signatures forged once such a machine exists. NIST IR 8547 deprecates the classical public-key algorithms after 2030 and disallows them after 2035.

**Post-quantum now:**

- **Service tokens** between our services are signed with ML-DSA-65 (FIPS 204). Service issuers accept nothing else, and the verifier takes the algorithm from configuration and the key, never from the token. Public keys are published as `AKP` keys in each service's JWKS. A token is about 4.5 KB; the 64 KB header limit and the 8 KB token limit leave room.
- **Outbound TLS** from every service uses `ultrafinance-kit/pqtls`: TLS 1.2 at least, TLS 1.3 whenever the peer offers it, with the hybrid groups X25519MLKEM768, SecP256r1MLKEM768 and SecP384r1MLKEM1024 offered first and the classical groups as a fallback. This covers Privy, the RPCs, Iris, Hyperliquid, JWKS downloads, S3, Resend, Redis and Postgres. A peer that only speaks classical TLS still connects.
- **Startup readiness log:** at boot each service logs `tls readiness` once for every https upstream, with the agreed `group` and `post_quantum`. A failed probe is a warning; it never blocks startup.
- **Already safe:** AES-256-GCM for sealed secrets, HMAC-SHA-256, the SHA-256 audit and ledger chains, and S3 SSE-KMS. All are symmetric or hashes, and keep enough strength against a quantum computer.

**Not post-quantum, and why:**

- **On-chain keys.** EVM and HyperCore use secp256k1 and Solana uses Ed25519, and Safe and Squads owners are those keys. The chains decide the signature scheme; we move when they ship post-quantum accounts.
- **Privy.** Wallet keys and our P-256 authorization signatures follow Privy's API. We move when Privy offers post-quantum authorization keys.
- **Circle CCTP attestations** are signed by Circle with secp256k1.
- **The staff sign-in provider** is a Stytch B2B project that signs session JWTs with RS256, accepted only from that issuer (`AUTH_STAFF_ALGORITHMS=RS256`, RSA keys of at least 2048 bits). The local dev issuer signs ES256. User issuers also accept EdDSA and ML-DSA-65 when listed, so the provider can switch with a settings change and no release from us.
- **Server certificates** are still classical everywhere, because public CAs do not issue post-quantum certificates yet. That is acceptable for now: a certificate only has to resist attack while the connection is being set up, and the recorded traffic is protected by the hybrid key exchange.

**What ops must set:**

1. **The load balancer** in front of each service: a TLS policy with TLS 1.3 and hybrid ML-KEM key exchange (on AWS, one of the `-PQ-` policies). Without it, traffic from clients to us is classical, whatever the service does.
2. **Postgres:** `POSTGRES_SSLMODE=verify-full`, with the provider's CA in the image's trust store. `require` encrypts but does not check who the server is. For the hybrid groups, the server must be built with OpenSSL 3.5 or later and list `X25519MLKEM768` in `ssl_groups` (Postgres 18), if the provider lets you set it.
3. **Redis:** `REDIS_BUSINESS_TLS=true`, and a server built with OpenSSL 3.5 or later so it can agree the hybrid group.
4. After each deploy, check the `tls readiness` lines. Any `post_quantum=false` upstream belongs on the watch list below.
5. **Rotating the service token key:** generate a new key with `cmd/authkey`. Publish the old public key next to the new one with `auth.WithPublicKey` for at least one token lifetime, then remove it.

**Watch list:**

- **Ethereum** has a post-quantum team (since January 2026) and EIP-8141 in draft. Base and HyperEVM will follow Ethereum.
- **Solana** is targeting post-quantum accounts by 2027-03-31 (Falcon signatures, Winternitz vaults).
- **Privy's roadmap,** for post-quantum authorization keys and wallets.
- **NIST IR 8547:** classical public-key algorithms are deprecated after 2030 and disallowed after 2035.
- **EO 14412** (June 2026): post-quantum key exchange by 2030-12-31, and post-quantum signatures by 2031-12-31, for high-value systems.
- **The JOSE ML-DSA draft** at the IETF: if the final `AKP` format changes, update `ultrafinance-kit/auth/mldsa.go`.

## 14. Go-live settings checklist

Every variable in the root `.env.example`, by provider, with the name docker compose gives it inside the service and what production needs. Classes: **(a)** the service refuses to start in production without it; **(b)** startup allows it empty but a named feature breaks or is unsafe; **(c)** optional, with a safe default; **(d)** local development only.

**Production gates.** Each service turns on its production checks from a different setting:

| Service | Setting | What it adds |
| --- | --- | --- |
| routing | `GIN_MODE=release` (also the code default) | requires `IDEMPOTENCY_HASH_KEY` and `JUPITER_FEE_OWNER`; refuses `IDEMPOTENCY_ALLOW_MEMORY=true` |
| vendoring | `GIN_MODE=release` | requires `ROUTING_URL`, which then requires `AUTH_SIGNING_KEY` |
| vendoring | `APP_ENV=production` | requires `RESEND_API_KEY` and `REDIS_BUSINESS_ADDRS` |
| wallet | `CHAIN_NETWORK=mainnet` | requires `REDIS_BUSINESS_ADDRS`, `ANCHOR_S3_BUCKET`, `PRIVY_CUSTOMER_WALLET_POLICY_ID`, a `PRIVY_DEPOSIT_POLICY_IDS` entry for every `DEPOSIT_CHAINS` chain, Circle, chain RPC and Hyperliquid addresses off testnet and sandbox hosts, and an active builder wallet once any business charges a trading fee. The wallet has no check tied to `GIN_MODE`. |

**Empty values.** Compose passes an empty or missing `.env` value as `FOO=""`. The services' `caarlos0/env` v11.4.2 applies `envDefault` to a set-but-empty value, and leaves a field with no default at its zero value without parsing it, so `""` never breaks parsing and never loses a default. It also means `""` cannot mean "none" for a list that has a default. Every (c) setting's code default equals its `.env.example` value, except `LOG_FORMAT` (code `json`), `GIN_MODE` (code `release`) and `ROUTING_HYPERLIQUID_API_FALLBACK_URLS` (code mainnet).

### Identity: who issues tokens in production

- **Staff tokens** (`AUTH_STAFF_*`, read by vendoring and wallet for `/admin/v1`) are session JWTs from a **separate Stytch B2B project used only for staff** (decided 2026-12-06). Stytch signs them with RS256, puts `iss` = `stytch.com/<project id>`, `aud` = `[<project id>]` and `sub` = the member id, and they live five minutes. The services accept RS256 from that issuer only, check `aud` against `AUTH_STAFF_AUDIENCE`, and find the staff row by `platform_user.subject` = `sub`; the role always comes from that row, never from Stytch's roles. A valid Stytch token for someone who is not an active staff member gets `403`.
- **User tokens** (routing's `AUTH_USER_*`) come from the same staff project (`AUTH_USER_ALGORITHMS=RS256`, `AUTH_USER_AUDIENCE=<project id>`). Stytch JWTs carry no `wallets` claim, so they reach market data but no account route; account routes stay with trusted service issuers.
- **The console's Stytch project is a different project.** Vendoring uses it only to prove console users' emails (email code, Google, SSO); console sessions are vendoring's own, and no service accepts the console project's JWTs. Never point `AUTH_STAFF_ISSUER` at it.
- **The local dev issuer** (`.dev/issuer`, served by the gateway on `:8090`, kid `uf-dev-issuer`, issuers `ultrafinance-dev-staff` / `ultrafinance-dev-users`) is never used in production. Replace it with the real provider's issuer string and https JWKS URL. Every service fetches each JWKS at startup and exits if one is unreachable.

### Stytch staff project setup (before go-live)

1. In the Stytch dashboard create a **new B2B project used only for staff**, separate from the console's project. Use its **live** environment in production; test projects issue from `test.stytch.com`.
2. Create one organization for the company. Set `auth_methods` to `RESTRICTED` with `allowed_auth_methods` = `sso` and `google_oauth` only. Set `email_allowed_domains` to the company domain, `email_jit_provisioning` to `RESTRICTED`, `email_invites` to `RESTRICTED`, and `sso_jit_provisioning` to `RESTRICTED` on the company's SSO connection. Gmail and other public domains cannot be allowed, by Stytch's rule.
3. Note the project id (`project-live-…`). Set, for vendoring and wallet: `AUTH_STAFF_ISSUER=stytch.com/<project id>`, `AUTH_STAFF_JWKS_URL=https://api.stytch.com/v1/b2b/sessions/jwks/<project id>`, `AUTH_STAFF_AUDIENCE=<project id>`, `AUTH_STAFF_ALGORITHMS=RS256`. For routing: `ROUTING_AUTH_USER_ISSUER`, `_USER_JWKS_URL`, `_USER_AUDIENCE` the same, and `ROUTING_AUTH_USER_ALGORITHMS=RS256`. Using a Stytch custom domain (CNAME) changes `iss` to that base URL; then set the issuer to the exact `iss` the tokens carry.
4. Have the first admin sign in once, copy their member id from the Stytch dashboard, and set `VENDORING_BOOTSTRAP_PLATFORM_ADMIN_ID` (a new UUID), `_SUBJECT` (the member id), `_EMAIL` and `_NAME`. Restart vendoring once; the row is written once.
5. Add every other staff member through `POST /admin/v1/platform-users` with `subject` set to their Stytch member id. Disabling the row (`PATCH … status=disabled`) cuts access at once, even while their five-minute Stytch JWT is still valid; also delete them from the Stytch organization.
6. The staff console sends the Stytch `session_jwt` as `Authorization: Bearer`, refreshing it through Stytch before its five-minute expiry.
7. Check: a staff member gets `200` on `GET /admin/v1/me` (vendoring) and on a wallet admin read; a member of the Stytch organization with no `platform_user` row gets `403`; a token from the console's Stytch project gets `401`.
8. Key rotation needs nothing from us: Stytch rotates the project's keys about every six months and serves old and new keys together for a month; an unknown `kid` makes the services fetch the key set again, at most once every 10 seconds.

### Set by compose, not in `.env.example`

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `POSTGRES_HOST` | all | a | `required,notEmpty`. |
| `POSTGRES_PORT` | all | c | `5432`. |
| `POSTGRES_SSLMODE` | all | b | Compose forces `disable`; the code default `require` is right for production, `verify-full` better. |
| `MIGRATE_POSTGRES_USER` / `_PASSWORD` | wallet `migrate` | a (migrate) | Compose fills them from `BUSINESS_POSTGRES_SUPERUSER*`. A role that may create roles and own tables. |
| `REDIS_BUSINESS_ADDRS` | all | a | Routing always (unless the dev memory mode is on); vendoring with `APP_ENV=production`; wallet on mainnet. |
| `REDIS_DATA_ADDRS` | routing | c | Parsed but not used by routing today. |
| `HTTP_ADDR` | all | c | `:8080`, `:8081`, `:8082`. |
| `API_LOG_RETENTION` / `API_LOG_DELETE_BATCH` | vendoring | c | `720h` / `5000`. |
| `JUPITER_SWAP_API` | routing | c | `v2`. |

### Postgres

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `BUSINESS_POSTGRES_DB` | vendoring, wallet (`POSTGRES_DB`) | a | `notEmpty`. One database for both. |
| `BUSINESS_POSTGRES_SUPERUSER` / `_PASSWORD` | postgres container; wallet `migrate` | a (migrate) / d | In production give the migrator its own login, not the cluster superuser. |
| `VENDORING_POSTGRES_USER` / `_PASSWORD` | vendoring (`POSTGRES_USER` / `_PASSWORD`) | a | The connection fails without them. |
| `WALLET_POSTGRES_USER` / `_PASSWORD` | wallet | a | Plain member of `uf_app`; startup refuses a superuser or table owner. |
| `WALLET_POSTGRES_PLATFORM_USER` / `_PASSWORD` | wallet | a | Member of `uf_platform`. |
| `WALLET_POSTGRES_RECONCILER_USER` / `_PASSWORD` | wallet | a | Member of `uf_reconciler`. |
| `ROUTING_POSTGRES_USER` / `_PASSWORD` / `_DB` | routing | a | Routing's own database. |
| `POSTGRES_MAX_OPEN_CONNS` / `_MAX_IDLE_CONNS` / `_LOG_QUERIES` | all | c | `25` / `10` / `false`. |

### Redis

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `REDIS_BUSINESS_USERNAME` / `_PASSWORD` | all | b | Whatever the managed Redis needs. Never also set the old `REDIS_USERNAME` / `REDIS_PASSWORD`: vendoring and wallet refuse to start when an old and a new name differ, and compose always passes the new ones. |
| `REDIS_BUSINESS_DB` / `_TLS` | all | c | `0` / `false`; `TLS=true` for a managed Redis. |
| `ROUTING_REDIS_DATA_USERNAME` / `_PASSWORD` / `_DB` / `_TLS` | routing | c | Parsed, not used today. |

### Server and shared limits

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `GIN_MODE` | all | a | `release` in production (`.env.example` has `debug`). |
| `VENDORING_APP_ENV` | vendoring | a | `production`. Empty falls back to `development`, which drops the Resend and Redis refusals. |
| `LOG_LEVEL` / `LOG_FORMAT` | all | c | `info` / `json`. |
| `SERVICE_VERSION` | all | c | Set to the release tag. |
| `TRUSTED_PROXIES` | all | b | The load balancer's CIDRs. Empty breaks per-address limits, lockouts, trusted networks and audit addresses. |
| `ROUTING_SERVICE_NAME`, `VENDORING_SERVICE_NAME`, `WALLET_SERVICE_NAME` | each | c | The repo names; also the issuer name in service tokens, so it must match the peers' `AUTH_SERVICE_ISSUERS` keys. |
| `RATE_LIMIT_RPS` / `_BURST`, `REQUEST_TIMEOUT`, `READ_TIMEOUT`, `READ_HEADER_TIMEOUT`, `IDLE_TIMEOUT`, `MAX_HEADER_BYTES`, `MAX_BODY_BYTES`, `GZIP_THRESHOLD_BYTES`, `IDEMPOTENCY_TTL`, `AUTH_CLOCK_SKEW` | all | c | The `.env.example` values. |
| `ROUTING_HTTP_CLIENT_TIMEOUT`, `_UPSTREAM_*`, `_VENUE_PRICE_MAX_AGE`, `_WRITE_TIMEOUT`, `_HTTP_WRITE_TIMEOUT`, `_SHUTDOWN_TIMEOUT`, `_ORDERBOOK_*`, `_PAGE_*`, `_CANDLE_DEFAULT_LOOKBACK`, `_IDEMPOTENCY_LOCK`, `_IDEMPOTENCY_MAX_KEYS_PER_CALLER` | routing | c | The `.env.example` values; `IDEMPOTENCY_LOCK > WRITE_TIMEOUT` and `HTTP_WRITE_TIMEOUT > max(REQUEST, WRITE)`. |
| `ROUTING_IDEMPOTENCY_HASH_KEY` | routing | a | Secret HMAC key; required in release. |
| `ROUTING_IDEMPOTENCY_ALLOW_MEMORY` | routing | d | Release refuses `true`. |
| `VENDORING_CORS_ALLOWED_ORIGINS` | vendoring | b | Our own https console and docs origins only. |
| `VENDORING_CORS_BUSINESS_REFRESH`, `_HTTP_WRITE_TIMEOUT`, `_SHUTDOWN_TIMEOUT`, `_IDEMPOTENCY_LOCK` | vendoring | c | `30s`, `40s`, `45s`, `60s` (over `REQUEST_TIMEOUT`). |
| `WALLET_HTTP_WRITE_TIMEOUT`, `_SHUTDOWN_TIMEOUT`, `_DRAIN_DELAY`, `_IDEMPOTENCY_LOCK` | wallet | c | `40s`, `45s`, `5s`, `60s`. |

### Staff auth, lockouts and console sign-in

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `AUTH_STAFF_ISSUER` / `AUTH_STAFF_JWKS_URL` | vendoring, wallet | a | `stytch.com/<staff project id>` / `https://api.stytch.com/v1/b2b/sessions/jwks/<staff project id>`; not the dev issuer. |
| `AUTH_STAFF_ALGORITHMS` | vendoring, wallet | b | `RS256` for Stytch. The default `EdDSA,ES256` is the dev issuer's, and with it every Stytch token gets 401. Only `EdDSA`, `ES256`, `RS256` and `ML-DSA-65` start. |
| `AUTH_STAFF_AUDIENCE` | vendoring, wallet | b | `<staff project id>`. Empty means each service's `AUTH_AUDIENCE`, which Stytch tokens never carry, so staff get 401. |
| `ROUTING_AUTH_USER_ISSUER` / `_USER_JWKS_URL` | routing (`AUTH_USER_*`) | a | The same Stytch staff project's issuer and JWKS; not the dev issuer. |
| `ROUTING_AUTH_USER_ALGORITHMS` / `_USER_AUDIENCE` | routing (`AUTH_USER_*`) | b | `RS256` / `<staff project id>`, as for staff. |
| `AUTH_LOCKOUT_WINDOW` / `_IP_FAILURES` / `_KEY_FAILURES` | vendoring, wallet | c | `15m` / `50` / `10`. |
| `SENSITIVE_RATE_LIMIT_RPS` / `_BURST`, `API_KEY_LAST_USED_EVERY` | vendoring, wallet | c | `0.2` / `10`, `1m`. |
| `VENDORING_CONSOLE_SESSION_TTL` / `_MFA_WINDOW` / `_INVITE_TTL` / `_CEREMONY_TTL` / `_RECOVERY_CODES` | vendoring | c | `12h` / `15m` / `72h` / `5m` / `10`. |
| `VENDORING_CONSOLE_INVITE_URL` | vendoring (`CONSOLE_INVITE_URL`) | b | The https console's `/invites/accept`. Empty falls back to `http://localhost:3000/invites/accept`, so invite emails would link to localhost. |
| `VENDORING_WEBAUTHN_RP_ID` / `_ORIGINS` | vendoring | b | The console's domain and https origin(s). Empty falls back to `localhost` / `http://localhost:3000` and passkeys fail. |
| `VENDORING_WEBAUTHN_RP_NAME`, `VENDORING_TOTP_ISSUER` | vendoring | c | `UltraFinance Console`, `UltraFinance`. |
| `VENDORING_BOOTSTRAP_PLATFORM_ADMIN_ID` / `_EMAIL` / `_NAME` | vendoring | b | All three or none; needed once so the first staff member exists. |
| `VENDORING_BOOTSTRAP_PLATFORM_ADMIN_SUBJECT` | vendoring | b | The first admin's Stytch member id (`member-live-…`). Empty means the admin id, which only the dev issuer signs, so in production the first admin cannot sign in without it. |

### Service-to-service keys

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `ROUTING_AUTH_SIGNING_KEY` / `_KEY_ID` | routing | a | ML-DSA-65 key (`go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey ultrafinance-routing-service`) and a production kid. Required once `WALLET_URL` is set; served at routing's `/.well-known/jwks.json`. Secret. |
| `ROUTING_AUTH_AUDIENCE` | routing; vendoring (`ROUTING_AUDIENCE`) | c | `ultrafinance-routing-service`; the same on both sides. |
| `ROUTING_AUTH_SERVICE_ISSUERS` | routing | b | `ultrafinance-vendoring-service=https://<vendoring>/.well-known/jwks.json`; without it the market sync gets 401. |
| `ROUTING_AUTH_TRUSTED_SERVICE_ISSUERS` | routing | c | Empty; only for a service allowed to act on any account. |
| `ROUTING_WALLET_URL` | routing (`WALLET_URL`) | b | `https://<wallet>`; empty makes Hyperliquid and Solana writes answer 503. |
| `ROUTING_WALLET_TIMEOUT` / `_RETRIES` / `_RETRY_BACKOFF` | routing | c | `10s` / `2` / `200ms`; timeout × (retries + 1) under `WRITE_TIMEOUT`. |
| `WALLET_AUTH_AUDIENCE` | wallet; routing (`WALLET_AUDIENCE`) | c | `ultrafinance-wallet-service`; the same on both sides. |
| `WALLET_AUTH_SERVICE_ISSUERS` | wallet | b | `ultrafinance-routing-service=https://<routing>/.well-known/jwks.json,ultrafinance-vendoring-service=https://<vendoring>/.well-known/jwks.json`; without routing its signing calls get 401, without vendoring the console's payouts, referral rewards and treasury pages do. |
| `WALLET_AUTH_SIGNING_KEY` / `_KEY_ID` | wallet | a | ML-DSA-65 key (`go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey ultrafinance-wallet-service`) and a production kid, set together. Required once `VENDORING_URL` is set; served at the wallet's `/.well-known/jwks.json`. Secret. |
| `WALLET_VENDORING_URL` | wallet (`VENDORING_URL`) | b | `https://<vendoring>`; empty refuses every World and Jupiter prediction order. Vendoring must list `ultrafinance-wallet-service=https://<wallet>/.well-known/jwks.json` in its `AUTH_SERVICE_ISSUERS` and grant the wallet `vendoring:read`. |
| `WALLET_VENDORING_AUDIENCE` / `_VENUE_CACHE_TTL` / `_TIMEOUT` | wallet | c | `ultrafinance-vendoring-service` (vendoring's `AUTH_AUDIENCE`) / `5s` / `5s`. |
| `WALLET_VENDORING_ISSUER` | wallet (`VENDORING_ISSUER`) | c | `ultrafinance-vendoring-service`, vendoring's `SERVICE_NAME`. The only issuer allowed on the console's `/internal/v1/apps/{app_id}/` payout, referral-reward and treasury routes. |
| `WALLET_ROUTING_ISSUER` | wallet (`ROUTING_ISSUER`) | c | `ultrafinance-routing-service`, routing's `SERVICE_NAME`. Allowed, beside `VENDORING_ISSUER`, on `GET /internal/v1/apps/{app_id}/accounts/{address}` only, which routing uses to check an API key's business owns an account. |
| `VENDORING_AUTH_SIGNING_KEY` / `_KEY_ID` | vendoring | a | ML-DSA-65 key and production kid; release requires `ROUTING_URL`, which requires them. Served at vendoring's `/.well-known/jwks.json`. Secret. |
| `VENDORING_AUTH_AUDIENCE` / `_SERVICE_ISSUERS` | vendoring | b | `ultrafinance-vendoring-service` / `ultrafinance-wallet-service=https://<wallet>/.well-known/jwks.json`, so the wallet can read prediction venue switches. |

In production: routing holds its signing key and trusts vendoring's JWKS; vendoring holds its signing key and trusts the wallet's; the wallet holds its signing key and trusts routing's and vendoring's JWKS.

### Secrets inside the business services

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `VENDORING_SECRET_SEAL_KEY` | vendoring | a | 32 bytes base64; encrypts stored secrets. Never rotate it casually. |
| `VENDORING_CUSTOMER_REF_HMAC_KEYS` / `_VERSION` | vendoring | a / c | `1=<base64 32 bytes>[,2=…]`; the version (`1`) must name a key. |
| `VENDORING_WEBHOOK_SECRET_ROTATION_GRACE` | vendoring | c | `24h`. |
| `WALLET_IDEMPOTENCY_HMAC_KEY` | wallet | a | At least 32 characters. |
| `WALLET_SQUADS_CREATE_KEY_SECRET` | wallet | a | At least 32 bytes; losing it loses the Squads create key. |

### Stytch (console email code, Google and SSO)

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `VENDORING_STYTCH_PROJECT_ID`, `_SECRET`, `_PUBLIC_TOKEN`, `_GOOGLE_REDIRECT_URL`, `_SSO_REDIRECT_URL` | vendoring | b | All five or none. Empty makes email-code, Google and SSO sign-in answer 503; passkeys still work. Redirect URLs https and registered in Stytch. |
| `VENDORING_STYTCH_ENV` | vendoring | b | `live` in production (default `test`). |
| `VENDORING_SSO_CONNECTION_LIMIT` | vendoring | c | `5`; match the Stytch plan. |

### Resend and email

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `RESEND_API_KEY` | vendoring, wallet | a (vendoring, `APP_ENV=production`) / b (wallet) | Secret. Without it the wallet only logs staff alerts. |
| `UF_EMAIL_FROM` / `UF_EMAIL_SECURITY_FROM` | vendoring, wallet | b | A domain verified in Resend. |
| `UF_APP_URL` | vendoring, wallet | b | The https console URL (`.env.example` has localhost). |
| `UF_BRAND_NAME`, `UF_EMAIL_ASSET_URL`, `UF_EMAIL_REPLY_TO`, `UF_HELP_URL`, `UF_SECURITY_URL`, `UF_PRIVACY_URL`, `UF_COMPANY_NAME`, `UF_COMPANY_ADDRESS`, `UF_SOCIAL_*` | vendoring, wallet | c | Defaults under `https://ultrafinance.xyz`; a social link shows only when set. |

### Webhooks, outbox, market sync and market policy (vendoring)

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `VENDORING_WEBHOOK_BATCH` / `_LEASE` / `_INTERVAL` / `_TIMEOUT` / `_MAX_ATTEMPTS` / `_DISABLE_AFTER_FAILURES` | vendoring | c | `10` / `5m` / `2s` / `10s` / `15` / `50`; lease at least twice the timeout. |
| `VENDORING_OUTBOX_KEEP_TOPICS` | vendoring | c | Empty. |
| `VENDORING_ROUTING_URL` | vendoring (`ROUTING_URL`) | a | `https://<routing>`; required in release. |
| `VENDORING_MARKET_SYNC_VENUES` / `_INTERVAL` / `_TIMEOUT` / `_DELIST_AFTER` / `_MAX_DELIST_PCT` / `_STALE_AFTER` | vendoring | c | All four venues / `1m` / `15s` / `3` / `20` / `15m`. |
| `VENDORING_MARKET_POLICY_*` | vendoring | c | `7` / `25` / `50` / `20` / `10` / `5s` / `15m`. |

### Privy (wallet)

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `WALLET_PRIVY_APP_ID` / `_APP_SECRET` | wallet | a | `notEmpty`; without them the wallet exits at start. Secret. |
| `WALLET_PRIVY_BASE_URL` | wallet | c | `https://api.privy.io`. |
| `WALLET_PRIVY_AUTHORIZATION_PRIVATE_KEY` / `_KEY_ID` | wallet | b | Both or neither; without them tills, payouts and trades fail at Privy. Secret. |
| `WALLET_PRIVY_CUSTOMER_WALLET_POLICY_ID` | wallet | a | Required on mainnet. |
| `WALLET_PRIVY_DEPOSIT_POLICY_IDS` | wallet | a | Mainnet: one per `DEPOSIT_CHAINS` chain, `base=<id>,solana=<id>`. |
| `WALLET_DEPOSIT_CHAINS` | wallet | c | `base,solana`. |
| `WALLET_PRIVY_CUSTOMER_SOLANA_WALLET_POLICY_ID` | wallet | b | Empty creates customer Solana wallets with no policy. |
| `WALLET_PRIVY_TILL_PAYOUT_CONDITION_SET_IDS` | wallet | b | `base=<id>,solana=<id>`; till payouts stay held until set. |
| `WALLET_PRIVY_HYPERCORE_TILL_CONDITION_SET_ID` | wallet | b | Without it the HyperCore till cannot usdSend to customers. |
| `WALLET_PRIVY_SOLANA_TILL_CCTP_BURNS` | wallet | b | `false`: the Solana till cannot burn through CCTP. |

### Wallet chains, workers, trading and fees

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `WALLET_CHAIN_NETWORK` | wallet | a | `mainnet` (default `testnet`); migrate with the same value. |
| `WALLET_BASE_RPC_URL`, `WALLET_SOLANA_RPC_URL` | wallet | a | Mainnet providers (`.env.example` has Sepolia and devnet, which mainnet refuses at startup, as it does a testnet `WALLET_HYPEREVM_RPC_URL`). |
| `WALLET_HYPEREVM_RPC_URL` | wallet | b | Empty: HyperCore → Base/Solana withdrawals are not followed. |
| `WALLET_CCTP_IRIS_URL` | wallet | a | Mainnet `https://iris-api.circle.com`. The default is the sandbox, which mainnet refuses at startup. |
| `WALLET_HYPERLIQUID_API_URL` | wallet | a | Mainnet `https://api.hyperliquid.xyz`; the default is testnet, which mainnet refuses at startup, as it does any host outside `HYPERLIQUID_MAINNET_HOSTS`. |
| `WALLET_HYPERLIQUID_WALLET_FALLBACK_URLS` | wallet | c | Empty; same network if set. |
| `WALLET_BASE_START_BLOCK`, `_SOLANA_START_SLOT`, `_HYPEREVM_START_BLOCK`, `_HYPERCORE_START_MS` | wallet | b | Just before the first wallet; `0` is the head at first run and misses earlier deposits. |
| `WALLET_STAFF_ALERT_EMAIL` | wallet | b | A monitored inbox; needs `RESEND_API_KEY`. |
| `WALLET_GAS_PRICE_SOURCE` | wallet | c | Must stay empty; business payouts answer 503 `fee_estimate_unavailable` until a source exists. |
| Every other `WALLET_*` worker, timeout, trade-limit, Solana venue program, `PHOENIX_API_URL` and builder setting | wallet | c | The `.env.example` values. On mainnet the wallet refuses to start if a business has a fee and no builder wallet is active. |

### S3 anchoring (wallet)

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `WALLET_ANCHOR_S3_BUCKET` | wallet | a | Mainnet; versioning, Object Lock and COMPLIANCE retention are checked at start. |
| `WALLET_ANCHOR_S3_REGION` / `_KMS_KEY_ID` | wallet | a | With a bucket; the KMS id is the full key ARN. |
| `WALLET_ANCHOR_S3_PREFIX` / `_RETENTION_YEARS` | wallet | c | `ledger` / `10`. |
| `WALLET_ANCHOR_S3_ENDPOINT` / `_PATH_STYLE` / `_ACCESS_KEY_ID` / `_SECRET_ACCESS_KEY` | wallet | c | Only for R2 or MinIO, or without a task role; keys both or neither. |

### Venues (routing; `PHOENIX_ONBOARDER` on wallet too)

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `ROUTING_JUPITER_FEE_OWNER` | routing | a | Solana public key receiving Jupiter platform fees; required in release. |
| `PHOENIX_ONBOARDER` | routing, wallet | b | Empty refuses Phoenix registration. |
| `ROUTING_SOLANA_RPC_URL` | routing | b | A paid mainnet RPC; empty silently uses the public fallback. |
| `ROUTING_HYPERLIQUID_API_URL` / `_API_FALLBACK_URLS` | routing | b | Both `https://api.hyperliquid.xyz` in production. An empty fallback becomes mainnet, which fails startup with a testnet primary. |
| `ROUTING_JUPITER_API_KEY` | routing | b | Without it the public Jupiter API rate-limits. Secret. |
| `ROUTING_JUPITER_TOKENS` | routing | c | Empty: the live catalog. |
| `ROUTING_WORLD_API_KEY` | routing | b | Required for World. Sent as the `x-api-key` header on every World markets and order request and never logged. Without it World's market API answers 401 (seen on 2026-12-06), so World markets, orders and the vendoring market sync for World fail. Secret. |
| `ROUTING_WORLD_MARKETS_URL` / `_ORDER_URL` | routing | c | Empty falls back to World's public proxies. A URL that carries the key still works, but prefer `ROUTING_WORLD_API_KEY`. |
| Every other `ROUTING_SOLANA_*`, `ROUTING_HYPERLIQUID_*`, `ROUTING_JUPITER_*`, `ROUTING_PHOENIX_*`, `ROUTING_WORLD_*` | routing | c | The `.env.example` values; fallback lists cannot be emptied to mean "none". |

### Frontend build args and local-only settings

| Variable | Service(s) | Class | Notes |
| --- | --- | --- | --- |
| `VITE_API_URL` | platform, web images | b | The https vendoring URL, baked in at build; empty shows sample data. |
| `VITE_ORG_ID` / `VITE_APP_ID` | platform | c | Empty. |
| `PORT_*` | compose | d | Host port bindings. |
| The dev issuer (`.dev/issuer`, gateway `:8090`) | compose | d | Replaced by the real staff and user issuers above. |
