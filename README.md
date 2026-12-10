# ultrafinance-wallet-service

The money side of UltraFinance: custody, deposits, payouts, on-chain movements, reconciliation and the double-entry ledger.

## About the Project

The wallet service holds and moves every dollar on UltraFinance. Business deposit addresses and payouts, the reserve (Safe on Base, Squads on Solana), Privy tills, customer wallets and Hyperliquid accounts all live here.

It reads every chain it touches, books each movement in a double-entry ledger, and reconciles the ledger with the chains and venues. It shares the vendoring service's Postgres 18 database.

Going live? Follow [PRODUCTION.md](PRODUCTION.md), the numbered checklist for databases, Privy, reserves, S3, scopes and the testnet checks still owed.

Built with Go, Gin, Postgres 18, Redis and Privy, across Base, Solana and Hyperliquid.

## Features

- **2-of-3 reserves.** Treasury sits in a Safe on Base and a Squads multisig on Solana.
- **Tills with limits.** Hot wallets refill and drain themselves within per-transfer and daily caps.
- **Every transaction checked before signing.** Each till transaction is inspected right before Privy signs it.
- **Double-entry ledger.** Every movement is posted as balanced entries, with checkpoints anchored to write-once storage.
- **Reconciliation.** The ledger is compared with each chain and venue, and a mismatch pauses signing.
- **Trade signing under business rules.** Customer trades are signed only within the business's leverage, price and rate limits.
- **Replay-safe writes.** Every send is retried under the same idempotency key, never twice.

## Getting Started

### Prerequisites

- Go 1.27.4 or later
- Postgres 18
- Redis, for shared rate limits and lockouts (optional locally)
- [`ultrafinance-kit`](https://github.com/EntrypointLabs/ultrafinance-kit) checked out in the same parent folder; `go.mod` points at `../ultrafinance-kit`
- The vendoring service's migrations applied to the same database
- A [Privy](https://privy.io) app for wallets and signing

### Installation

```sh
cp .env.example .env    # fill in the required values
make migrate            # run the vendoring service's `make migrate` first; logs in as MIGRATE_POSTGRES_USER, a role that may create roles
make run                # logs in as POSTGRES_USER, a plain uf_app member; refuses to start as a superuser, a table owner or a ledger_owner/uf_platform member
```

## Usage

### Who May Call

- **`/v1`**: secret or agent API keys only; publishable keys are refused on every route. Each route also needs its scope: `treasury:read` (treasury, unattributed transfers, deposit addresses, customer balances), `treasury:write` (create deposit addresses), `allocations:write`, `movements:read`, `payouts:read`, `payouts:write` (payouts; keys may not add or remove payout destinations, which answers 403 `destination_console_only`: they are managed in the console) `ledger:read` (ledger transactions and entries), `referral:read` (referral rewards) and `referral:write` (cancel a reward or mark one paid). Retry keys are kept per API key. A key must also be called from the app's trusted networks and its own `allowed_ips`, where either is set (set by the business in the vendoring console); otherwise it answers 403 `ip_not_allowed`.
- **`/admin/v1`**: a staff token whose `sub` is an active `platform_user.subject` (the Stytch member id in production, where staff tokens are RS256 session JWTs from the Stytch staff project; see `AUTH_STAFF_ALGORITHMS` and `AUTH_STAFF_AUDIENCE`), otherwise `403`; most routes also check the stored role, never a role from the token.
- **`/internal/v1`**: a service token with `wallet:read`, and `wallet:write` for writes. `POST /internal/v1/apps/{app_id}/customers/{id}/hyperliquid/sign`, which has a customer's wallet sign a trade, needs `hyperliquid:sign` instead of `wallet:write`; give that scope to the routing service and nothing else. Privy's customer-wallet policy sees only a hash of a Hyperliquid trading action, so it cannot tell an order from a vault or sub-account transfer: this route's action-type check is the only barrier, and no other code path signs trading messages for a customer's wallet. The route also holds every order to the business's own trading rules from the shared tables: perps approved and on, the market enabled for the app (reduce-only orders only on a `reduce_only` market, nothing on a delisted one), leverage under the lowest of the venue, market, perps-ceiling, app-market and customer-tier caps and the business's trading policy caps (for every market and for the market's asset class), and prices within the app's band of the venue mid (default 5%). An order may name a builder only when it is our platform builder at exactly the customer's fee (see "Business trading fees" below); any other builder is refused with `422 builder_fee_mismatch`. Each business has a trade-signing rate shared by every replica. `GET /internal/v1/hyperliquid/accounts/{address}` (same scope) tells the routing service which business and customer own an account, and the `builder` (address and fee) its orders must carry. Refusals answer `422 trade_refused` (or `422 leverage_above_cap` with `X-Leverage-Asset` and `X-Leverage-Cap` when the account's leverage must be lowered before an opening order), missing venue prices `503 market_data_unavailable`, the rate `429 rate_limited` with `Retry-After`. Staff read and set band and rate at `GET`/`PUT /admin/v1/apps/{app_id}/trading-limits` (admin or risk to change; repeats are recorded once). Customer Solana trades go through `POST /internal/v1/apps/{app_id}/customers/{id}/solana/sign` (`solana:sign`) for the venues `jupiter`, `phoenix`, `world` and `jupiter_pm` (Jupiter prediction markets); a World or `jupiter_pm` buy (positive `notional_usdc`) is signed only while the business has that prediction venue switched on in the vendoring console, read from vendoring at `VENDORING_URL` (unset or unreachable refuses with `503 prediction_venues_unavailable`); a sell (`notional_usdc` 0) is signed whether the venue is on or off, so customers can always exit, and never waits on vendoring. A World order carrying a co-signer (World's Lander) is refused until `SOLANA_VENUE_COSIGNERS_WORLD` lists that key. The vendoring service reads one business's payouts, payout destinations, referral rewards and treasury, adds and removes its payout destinations for the console (`POST`/`DELETE .../payout-destinations`, the create body naming the console user in `requested_by`), and cancels or marks paid its rewards, under `/internal/v1/apps/{app_id}/...` with `wallet:read` (`wallet:write` and an `Idempotency-Key` for the writes); the replies are the `/v1` ones. Only tokens whose issuer is `VENDORING_ISSUER` (default `ultrafinance-vendoring-service`) may call those routes; any other service, routing included, gets 403 whatever its scopes. The one exception is the read-only `GET /internal/v1/apps/{app_id}/accounts/{address}` (`wallet:read`), which `ROUTING_ISSUER` (default `ultrafinance-routing-service`) may call too: it answers `{"customer_id","address"}` when the address is a wallet of one of that business's customers on any chain, and `404 account_not_found` otherwise. `GET /internal/v1/venue-fills?venue=&account=&limit=` (`wallet:read`) lists one venue account's settled fills, newest first (`limit` 1 to 1000, default 100; an unknown account gives an empty list).

Rate limits run per client address on every route and per signed-in caller after the guard; payout and staff signing and setup writes add tighter limits of their own, and repeated `401`s lock out the address or API key id with `429 locked_out`. With `REDIS_BUSINESS_ADDRS` set (the old `REDIS_*` names still work, with a warning) they are shared by every replica (required on mainnet); if Redis is unreachable every replica counts in Postgres instead and `/healthz` reads `degraded`, and if Postgres fails too the request is refused with `503`, never let through. Every audit event records the caller's address, user agent and `X-UF-Device-Id`; see PRODUCTION.md, "Rate limits, lockouts and the audit trail's caller".

`cmd/wallet`'s tests walk every registered route and fail on any `/v1` route a publishable or unscoped key can reach, and on any `/admin/v1` route a stranger or disabled staff member can reach.

### API Docs

```sh
make docs   # regenerates docs/docs.go and docs/swagger.yaml from the handler annotations
```

Every route, business, admin and internal, carries swag annotations; `SWAG_DIRS` in the Makefile lists the handler packages and `.swaggo` makes amounts plain strings. The running service serves the API reference at `/docs` and the spec at `/docs/openapi.json`.

### Tills

Base, Solana and HyperCore tills follow the same rules. Each has a float rule per asset: below `low_water` the float worker refills it up to `target`; above the optional `high_water` it sends the surplus back down to `target`, at most `max_per_transfer` at a time (a Base or Solana till straight to its 2-of-3 reserve, the HyperCore till to the Base till, whose own ceiling sends it on). Before every till signature, on all three chains, the signing gate runs with the till's cap lock held and checks `max_per_transfer` and the rolling 24-hour `max_per_day`, counting plain transfers, CCTP burns and HyperCore withdrawals together, as well as signing pauses, wallet status and open reconciliation mismatches.

Until a chain has its active till and that till's Privy allowlist, `POST /v1/customers/{id}/allocations` and `/deallocations` answer `503 not_configured` with a plain message. Nothing is stored for the `Idempotency-Key`, so the same request succeeds once setup is finished. The same holds for a refusal that rests on money that can still move: `402 insufficient_funds` when the treasury is too small for an allocation, and `422` when a deallocation asks for more than is allocated or withdrawable. Each answer carries `Idempotent-Transient: true`, and the same key is checked afresh once the money is there.

Privy cannot back every rule up. On Base it pins burns to our tills and caps them per day; on HyperCore it pins recipients but cannot cap amounts, which are decimal strings; on Solana it can only allow or refuse Circle's whole CCTP program. So `AddressSigner` checks each till transaction itself right before Privy signs, on all three chains:

- **Base (EVM)**: no ETH ever leaves; the call must be a USDC transfer to its movement's destination, a CCTP burn to the movement's destination till, the approval of Circle's TokenMessenger, receiving a CCTP mint, a pull from the reserve into the till itself, or a 0 ETH, no-data send to itself that fills a stuck nonce. Anything else is refused before Privy is called.
- **Solana**: the transaction may hold only the instructions we build.
- **HyperCore**: only usdSend and CCTP withdrawals. A CCTP withdrawal (`sendToEvmWithData`) must pay the movement's destination and name, as `destinationChainId`, the CCTP domain of the chain the movement recorded when the float worker created it (`movement.destination_chain_id`): the same EVM address exists on every EVM chain, so the recipient alone does not pin where the money lands. A movement with no chain recorded is refused (`till_destination_chain`).

Every burn must carry exactly the domain, mint recipient, caller and hook of the till its movement names, and what leaves the till must equal the movement being signed. With `PRIVY_SOLANA_TILL_CCTP_BURNS=true` that check is the only control on where a Solana till's burn goes.

### Reconciliation

The reconciler (`internal/reconcile`, every `RECONCILE_EVERY` and on `POST /admin/v1/reconciliation/runs`) compares each wallet and venue holding with the chain or venue, a batch at a time and each read under a timeout. A difference is read again after a short wait and only counts as a mismatch when ledger and chain both show the same thing twice. A holding that cannot be compared (a movement in flight, venue events not booked yet, a failed or timed-out read) is skipped and recorded in `reconciliation_skip`, listed under `skipped` on the run; a skip pauses nothing and alerts no one.

A customer's Phoenix holding is compared with Phoenix's API (`PHOENIX_API_URL`): the trader's settled collateral over all its subaccounts (`/v1/trader/state`), as it is, because settlement books every part of it: deposits and withdrawals (`phoenix_collateral`), realised pnl and fees (`phoenix_trades`), and each settled funding payment from `/v1/trader/{authority}/funding-history` as `trade_settlement` (`phoenix_funding`). Unrealised pnl and unsettled funding are on neither side. A customer whose Phoenix history shows a trade, funding payment or deposit newer than its settlement cursor, or whose stream is stalled, is skipped as in flight.

Jupiter prediction market (`jupiter_pm`) orders are settled from Jupiter's history (`JUPITER_PM_API_URL`, default `https://api.jup.ag/prediction/v1`, with `JUPITER_API_KEY`; without a key they are not settled and the service logs a warning at startup): deposits move into the position at cost, fills, sales, payouts, lost positions and refunds move cash back and realise pnl. Wallet transactions calling `SOLANA_VENUE_PROGRAMS_JUPITER_PM` are left to that stream. An open prediction position is not a token in the wallet, so a customer holding one shows as a mismatch until it settles.

### Stuck Work Staff Handle

- **Settlement stopped by the ledger**: when the ledger refuses a trading-result post (a frozen account, a balance that would go below zero), that account's stream stops at the event so nothing after it is skipped; its other streams carry on. Staff get one `settlement_stalled` alert per account, stream and event, and `GET /admin/v1/settlement/stalls` lists every stopped stream. Fix the cause and the next pass posts it and clears the stall.
- **Failed unattributed returns**: `POST /admin/v1/unattributed/{id}/return/retry` with `{"attempt": 2, "reason_code": "..."}` starts the next attempt (admins only). It is refused while any earlier attempt is still open or its reserve proposal is not closed; if the sweep to the reserve failed, the retry sweeps again as the next sweep attempt. Repeating the same attempt returns the same movement.
- **Claim or return, never both**: an unattributed transfer is either claimed for a business (it becomes `claimed`) or sent back (it becomes `returned`). Both take the same lock on the transfer; a claim is refused (409) while a return could still pay, a return is refused (409) once claimed, and the reserve re-checks right before it builds a return.
- **Failed deposit sweeps** are retried by the `deposit sweep retries` worker as a new attempt (`deposit_sweep:<transfer>:<n>`) after a wait that doubles from 30 seconds up to `WORK_BACKOFF_MAX` (default 5 minutes). A new attempt is only written once the latest one failed, so a deposit never has two live sweeps.
- **Transfers between our own addresses with no leg** (`internal_transfer_unmatched`): the chain reader links a transfer from one of our addresses to another to the movement leg that sent it. If no single leg fits, the transfer is marked `internal`, nothing is posted and staff get one alert per transfer; reconciliation shows the difference until staff find out who signed it.
- **Transfers that fail to confirm** (`transfer_confirm_failing`): the row waits in `work_backoff` and the reader confirms the rows behind it; staff hear on the first failure only.
- **Movements the worker keeps failing on** (a paused business, a till cap, Privy down) wait in `work_backoff` under `movement_worker:<id>` so newer movements still go out. A resend always passes the signing gate again first.
- **Payouts waiting for the business's approval**: a business may save an approval policy in the console (`payout_approval_policy`: a USD threshold, 1 to 3 approvals, and whether admins may approve as well as owners). A payout of that size or more made while the policy is on keeps the number it needs (`approvals_required`), is held in the ledger as usual and stays `requested`; the dispatcher skips it until that many people other than the one who asked approved it (`approved_at`). A rejection cancels it with `failure_code` `rejected`, gives the held amount back and sends `payout.failed`. The wait and its end are announced once per payout: `payout.approval_requested` when the payout is made, `payout.approved` with the approval that completes the count and `payout.rejected` next to `payout.failed`, each carrying the payout, plus the internal rows `payout_approval.requested` and `payout_approval.decided`, which the vendoring service turns into emails to the people who may approve and to the person who asked. Each person's decision is one `payout_decision` row, so a repeat changes nothing. The vendoring service reads and saves the policy and sends the decisions under `/internal/v1/apps/{app_id}/payout-approval-policy` and `.../payouts/{id}/approve` and `/reject`; it checks the person's role. This is on top of, not instead of, the reserve's own signers.
- **Bank payouts**: once sent to the provider, a payout is only failed when the provider refuses it for good (`fiat.Rejected`); any other error leaves it `sending` and it is retried with the same reference. A destination with open payouts cannot be removed (409).

### Database

| Migration | Owner | What it does |
| --- | --- | --- |
| vendoring `20261203000000_initial_schema` (001) | vendoring service | reads `app`, `customer`, `console_user`, `platform_user`, and for trade limits `market`, `app_market`, `app_capability`, `app_product`, `tier_limit`, for builder fees `app_trading_fee`, and for referrals `referral_settings`, `referral_code` and `referral`; uses `outbox`, `idempotency_record`, `provider_call`, `inbound_event`, `audit_event` |
| `20261204000000_initial_schema` (002) | this service | the whole wallet schema in one file: every wallet table, the ledger with `ledger_post` and its posting rules, the signature record, the write guards, and the grants uf_app, uf_platform and uf_reconciler need on these tables and on the 001 tables above |
| `20261209180000_payout_approvals` | this service | `payout_approval_policy` (a business's own rule for approving payouts), `payout_decision` (each person's approval or rejection) and the `approvals_required` and `approved_at` columns on `payout` |

The two services keep separate migration records (`bun_migrations` and `wallet_bun_migrations`).

### The Ledger

Nothing writes ledger tables directly. `internal/ledger` is the only writer and it only calls `ledger_post()`, which refuses anything unbalanced, cross-business, not allowed for the kind, unbacked by a real record, or that would take a balance below zero. Amounts are strings of whole base units (1 USDC is `"1000000"`), `model.Amount` in Go, never floats. Every key is built from the source event with `ledger.Key`, so a retry posts nothing new.

### The Signature Record

Every signature any of our Privy wallets makes is kept in `signature_record`: platform and deposit wallet transactions, CCTP approvals, nonce fills, HyperCore sends, Solana transactions, and every customer trade. Each Privy call writes an `attempted` row, committed before Privy is asked, then a `signed` row (with the transaction hash or signature) or a `failed` row (with the reason), linked by `attempt_id`. A crash while Privy signs leaves the `attempted` row; the retry gets the same signature back and the table keeps one `signed` row per wallet, purpose and request however often it is replayed. `request_hash` is the SHA-256 of exactly what was signed and `summary` is its decoded form. Refusals to sign (the gate, the till checks, the customer-wallet rule, the trade limits) are `refused` rows, kept once per business, customer, wallet, purpose and reason every five minutes. Each reserve proposal we build for the signers is a `proposed` row, written by a trigger. Rows carry the movement, leg, customer, provider call, calling service and request id.

The runtime role can only insert; triggers refuse update, delete and truncate for every role, the table owner and the superuser included. Staff read it at `GET /admin/v1/signatures`, and a business reads its own, customer trades included, at `GET /v1/signatures` with `movements:read`; both filter by customer, wallet, purpose, outcome and time and page with `after`. It is checkpointed and anchored like the ledger, below.

### Ledger Checkpoint Anchoring

A housekeeping pass hashes every new ledger entry into a chained checkpoint digest, then copies each digest to S3 at `<ANCHOR_S3_PREFIX>/ledger-checkpoint/<to_seq>`. The same pass checkpoints the signature record into its own chain, anchored at `<ANCHOR_S3_PREFIX>/signature-checkpoint/<to_seq>`, under the same rules. Every object is written with `If-None-Match: *`, Object Lock in COMPLIANCE mode until now + `ANCHOR_S3_RETENTION_YEARS` (default 10), SSE-KMS with `ANCHOR_S3_KMS_KEY_ID`, and Content-MD5 plus SHA-256 checksums. A replica that loses the race reads the stored digest back: same digest returns the same reference, a different digest is an error and the checkpoint stays unanchored. Nobody, including the root account, can change or delete a locked object before its date. The anchor for a key is always its oldest version, found by listing the key's versions, so even if a delete marker were placed on a key and a new digest written after it, reads and `verify-checkpoints` still use the first digest and report the later write as a mismatch.

With `ANCHOR_S3_BUCKET` set, startup refuses unless the bucket has versioning Enabled, Object Lock Enabled and a COMPLIANCE default retention. Without it checkpoints are still written but stay unanchored, and that is logged once an hour; that is allowed only on testnet, and with `CHAIN_NETWORK=mainnet` the service refuses to start without a bucket. `ANCHOR_S3_ENDPOINT`, when set for R2 or MinIO, must be https.

To check the chain, point the service at a read replica and run:

```sh
POSTGRES_HOST=<replica> go run ./cmd/wallet verify-checkpoints
```

It recomputes every ledger and signature record checkpoint as `uf_reconciler`, checks each links to the previous one, compares every anchored digest with S3, and exits 1 on the first difference.

#### Bucket Setup

Object Lock can only be turned on when the bucket is created. Use a dedicated bucket, ideally in a separate AWS account the service account cannot administer.

```sh
aws s3api create-bucket --bucket uf-ledger-anchors --object-lock-enabled-for-bucket \
  --create-bucket-configuration LocationConstraint=eu-west-1
aws s3api put-object-lock-configuration --bucket uf-ledger-anchors --object-lock-configuration \
  '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"COMPLIANCE","Years":10}}}'
aws s3api put-public-access-block --bucket uf-ledger-anchors --public-access-block-configuration \
  BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
aws s3api put-bucket-ownership-controls --bucket uf-ledger-anchors \
  --ownership-controls 'Rules=[{ObjectOwnership=BucketOwnerEnforced}]'
```

Use a customer-managed KMS key whose key policy lets the writer role only `kms:GenerateDataKey` and `kms:Decrypt` (needed for the read-back), and lets nobody but key admins schedule deletion. Enable CloudTrail data events on the bucket.

#### Bucket Policy

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "DenyDeletes",
      "Effect": "Deny",
      "Principal": "*",
      "Action": ["s3:DeleteObject", "s3:DeleteObjectVersion", "s3:DeleteBucket", "s3:PutLifecycleConfiguration"],
      "Resource": ["arn:aws:s3:::uf-ledger-anchors", "arn:aws:s3:::uf-ledger-anchors/*"]
    },
    {
      "Sid": "DenyLockChanges",
      "Effect": "Deny",
      "Principal": "*",
      "Action": ["s3:BypassGovernanceRetention", "s3:PutObjectRetention", "s3:PutObjectLegalHold", "s3:PutBucketObjectLockConfiguration", "s3:PutBucketVersioning"],
      "Resource": ["arn:aws:s3:::uf-ledger-anchors", "arn:aws:s3:::uf-ledger-anchors/*"],
      "Condition": {"ArnNotLike": {"aws:PrincipalArn": "arn:aws:iam::<ACCOUNT>:role/uf-anchor-break-glass"}}
    },
    {
      "Sid": "DenyWithoutKMS",
      "Effect": "Deny",
      "Principal": "*",
      "Action": "s3:PutObject",
      "Resource": "arn:aws:s3:::uf-ledger-anchors/*",
      "Condition": {"StringNotEquals": {"s3:x-amz-server-side-encryption": "aws:kms"}}
    },
    {
      "Sid": "DenyOtherKMSKey",
      "Effect": "Deny",
      "Principal": "*",
      "Action": "s3:PutObject",
      "Resource": "arn:aws:s3:::uf-ledger-anchors/*",
      "Condition": {"StringNotEquals": {"s3:x-amz-server-side-encryption-aws-kms-key-id": "<KMS_KEY_ARN>"}}
    },
    {
      "Sid": "DenyWithoutComplianceLock",
      "Effect": "Deny",
      "Principal": "*",
      "Action": "s3:PutObject",
      "Resource": "arn:aws:s3:::uf-ledger-anchors/*",
      "Condition": {"StringNotEquals": {"s3:object-lock-mode": "COMPLIANCE"}}
    },
    {
      "Sid": "DenyInsecureTransport",
      "Effect": "Deny",
      "Principal": "*",
      "Action": "s3:*",
      "Resource": ["arn:aws:s3:::uf-ledger-anchors", "arn:aws:s3:::uf-ledger-anchors/*"],
      "Condition": {"Bool": {"aws:SecureTransport": "false"}}
    }
  ]
}
```

COMPLIANCE mode already stops anyone deleting or shortening a lock before its date; the deny statements also stop a quieter attack such as suspending versioning or adding a lifecycle rule. Keep the break-glass role unused and alarmed.

#### Writer Role (the wallet service)

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": ["s3:PutObject", "s3:GetObject", "s3:GetObjectVersion"], "Resource": "arn:aws:s3:::uf-ledger-anchors/ledger/*"},
    {"Effect": "Allow", "Action": ["s3:GetBucketVersioning", "s3:GetBucketObjectLockConfiguration"], "Resource": "arn:aws:s3:::uf-ledger-anchors"},
    {"Effect": "Allow", "Action": "s3:ListBucketVersions", "Resource": "arn:aws:s3:::uf-ledger-anchors", "Condition": {"StringLike": {"s3:prefix": "ledger/*"}}},
    {"Effect": "Allow", "Action": ["kms:GenerateDataKey", "kms:Decrypt"], "Resource": "<KMS_KEY_ARN>"}
  ]
}
```

No plain `s3:ListBucket`, no delete, no retention or legal-hold actions; `s3:ListBucketVersions` is limited to the `ledger/` prefix and is needed to find each key's oldest version. The bucket policy above denies `s3:DeleteObject` and `s3:DeleteObjectVersion` to everyone, so no delete marker can be placed in the first place. The verifier can run under a separate read-only role with only the `Get*` actions, the same `s3:ListBucketVersions` grant and `kms:Decrypt`. Prefer the task or instance role; leave `ANCHOR_S3_ACCESS_KEY_ID` empty. For R2 or MinIO set `ANCHOR_S3_ENDPOINT` and `ANCHOR_S3_PATH_STYLE=true`; the store must support Object Lock and conditional writes.

### Copy Trading

The vendoring service runs copy trading; this service gives it fills, customer figures and the ledger for fees, all under `/internal/v1/apps/{app_id}/...` and only for `VENDORING_ISSUER`. [docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md) has the design notes.

- **Fill feed** (`GET .../fills?after=&after_ref=&limit=`, `wallet:read`): the business's Hyperliquid and Phoenix fills in the order settlement recorded them, each with its side (`buy`/`sell`) and, on Hyperliquid, the signed position before it (`start_position`). It reads `venue_fill`, so it does not matter whether a fill came from a venue stream or was written any other way. A fill can commit a moment after a later-recorded one, so readers go back a little and drop repeats by `external_ref`.
- **Trading summary** (`GET .../customers/{customer_id}/trading-summary`, `wallet:read`): the customer's USDC balance in the ledger, realised Hyperliquid and Phoenix results after fees (all time and 30 days), 30-day fill volume, the products traded in 30 days, and the copy fees paid to them as a trader.
- **Copy fees** (`POST .../copy-fees/accruals` and `.../copy-fees/settlements`, `wallet:write` and an `Idempotency-Key`): `copy_fee_accrual` moves a fee from the copier's `customer_balance` into the business's `copy_fee_payable`; `copy_fee_settlement` pays accrued fees out of it to the trader's `customer_balance` and the business's `business_fee_revenue`. Both are keyed by the engine's own `ref`, so a repeat returns the first transaction, and both answer `402 insufficient_funds` without posting when a balance is too small. They are owner-side moves: the USDC stays in the copier's venue account until it is moved like any other balance.

### Referral Rewards

The vendoring service keeps each business's referral rules, codes and links; `internal/referral` works out what each link earns and pays it. [docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md) has the design notes.

- **What earns**: a signup bonus, a bonus on the referee's first allocation of at least the minimum, a bonus on their first trading result or fee, and a share of every business fee charged to the referee inside the share window. Bonuses go to the referrer, the referee or both; the fee share to the referrer. Amounts and the window come from the settings version the link was made under, with the code's own rates in place of the settings; the program switch, hold, caps and payout mode come from the version in force now.
- **Caps**: each reward is recorded under an advisory lock per business and cut to what the referrer's lifetime cap and the business's calendar-month cap (UTC) leave, keeping the original in `capped_from`; a reward cut to nothing is recorded as cancelled (`cap_reached`). Only `active` links earn; a link in `review` earns once made active, and voiding a link cancels its unpaid rewards.
- **Hold and payment**: rewards stay `pending` for `hold_days`, when the business may cancel them (`POST /v1/referral-rewards/{id}/cancel`). Then, in **auto** mode, the reward is paid like an allocation: one transaction posts `referral_reward` (fee revenue first, then treasury, into the recipient's balance) and queues the transfer to their HyperCore account. A business that cannot cover it leaves the reward `payable`; it waits in `work_backoff` and the business (`referral.reward.unfunded`) and staff (`referral_unfunded`) are told once. A failed transfer gives the money back to the treasury and the reward is paid again under its next attempt. In **business** mode the reward is `released` (`referral.reward.due`) and the business pays it itself, then may call `POST /v1/referral-rewards/{id}/paid`.
- **Reading**: businesses list rewards at `GET /v1/referral-rewards` (filter by `customer_id`, `referral_id`, `status`), staff at `GET /admin/v1/apps/{app_id}/referral-rewards`. Webhooks: `referral.reward.due`, `.paid`, `.cancelled`, `.unfunded`. Amounts are USDC base units.
- **Safe to repeat**: `referral_reward` is unique on link, recipient, trigger and source, so an event is rewarded once however many replicas accrue; payment is keyed by reward and attempt. The runtime role may only change a reward's status columns, a trigger refuses reopening a cancelled or paid reward or changing what it is for, and rows are never deleted. Both workers run every `REFERRAL_EVERY` (default 30s).

### Refused Trade Signatures

The two signing routes (`.../hyperliquid/sign` and `.../solana/sign`) answer a refusal with a stable code and a message written for the caller; routing passes both on unchanged. Every refusal in the table that rests on the business's settings, the market, the clock or the account (all but the `503`s and `429`, which no retry key keeps anyway) carries `Idempotent-Transient: true`, so routing keeps nothing for the caller's `Idempotency-Key` and the same key is checked again once the condition clears.

| Status | Code | Meaning |
| --- | --- | --- |
| `422` | `trade_refused` | the order is outside the business's trading rules; the message says which |
| `422` | `order_above_cap` | the order moves more than the business's largest order |
| `422` | `daily_turnover_exceeded` | the order would take the customer past the business's daily turnover |
| `422` | `price_outside_band` | the price is too far from the market |
| `422` | `leverage_above_cap` | the account's leverage must be lowered first |
| `422` | `builder_missing` | the business charges a trading fee but no builder wallet is active |
| `422` | `builder_fee_mismatch` | the order's builder fee is not the customer's fee |
| `423` | `signing_paused` | trading is paused for the business |
| `423` | `customer_inactive` | the customer is not active |
| `423` | `signing_refused` | the wallet has an open reconciliation mismatch |
| `503` | `market_data_unavailable`, `prediction_venues_unavailable`, `unavailable` | a check could not be made; nothing was signed, retry |

### Business Trading Fees

A business may charge its customers a fee on every perp fill (`app_trading_fee` in the vendoring tables). Hyperliquid collects it for us as a builder fee; `internal/signing/builderfee.go` and the builderfee section of [docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md) have the rules.

- **Builder**: one platform wallet with role `builder`, on HyperCore only, created through platform setup and holding at least 100 USDC. Its Privy policy allows L1 actions and usdSend to our HyperCore tills only, and the signer lets it sign nothing but the claim the claimer built and a staff sweep's exact send to the active HyperCore till.
- **Approval**: the approval worker has each activated customer account sign approveBuilderFee for the builder at `BUILDER_MAX_FEE_TENTH_BPS`, once, and records it in `builder_approval`. The venue is asked first, the nonce is stored before signing, and every signature lands in `signature_record` (`builder_approval`).
- **Orders**: the trade signer refuses an order unless it carries exactly the builder and the customer's fee (the business's fee less a live referee discount, rounded down), or no builder when that fee is 0 or the account has not approved yet (`422 builder_fee_mismatch`, with `X-Builder-Address` and `X-Builder-Fee`). The account lookup returns the same `builder`. While a business charges a fee and no builder wallet is active, its opening orders are refused with `422 builder_missing` and its closing orders, cancels and leverage changes still go through with no builder; the service starts anyway and logs a warning naming how many businesses are affected.
- **Ledger**: settlement splits each fill's `builderFee` out of its venue fee and posts it as `business_fee`, from the customer's balance to the business's fee revenue, with the coins moving from the customer's venue holding to the builder's.
- **Claims**: the claim worker collects the builder's unclaimed rewards every `BUILDER_CLAIM_EVERY` once they reach `BUILDER_CLAIM_MIN_USDC`. The claim books nothing; reconciliation adds the unclaimed rewards to the builder's balance.
- **Sweeps**: collected fees stay in the builder until staff move them. An admin asks with `POST /admin/v1/builder/sweeps` (`amount`, `reason_code`, `Idempotency-Key`); the sweep always goes to the one active HyperCore till, and is refused when the ledger does not hold that much in the builder beyond open sweeps or when the builder would keep under 100 USDC on Hyperliquid. The movement worker sends it like any HyperCore send, and the ledger books a `builder_sweep` location move when it lands. Any staff member lists sweeps at `GET /admin/v1/builder/sweeps` and reads one at `GET /admin/v1/builder/sweeps/{id}`. PRODUCTION.md has the procedure.

### Running Many Replicas

Every replica runs every worker. Work is claimed with `FOR UPDATE SKIP LOCKED`, leases or Postgres advisory locks, so replicas never do the same job twice, and a replica that dies frees its locks with its connection.

- **Workers** all run through `kit/worker`. A failed round backs off exponentially with jitter, up to `WORKER_MAX_BACKOFF`, so a provider outage does not turn into a hot loop. After `WORKER_ALERT_AFTER` failures in a row, staff get one `worker_failing` alert, at most one per worker per hour. A panic in a round is logged and counted as a failure.
- **Intents** are written before every outside call (`provider_call` for a business, `platform_provider_call` for our own). A crash can leave one `pending`. The intent checker looks at intents older than `INTENT_STALE_AFTER` and settles each one from the row it was for: a leg with a transaction hash means the call succeeded, and a cancelled payout means it failed. It never calls a provider or sends anything. When it cannot tell, it marks the intent `unknown` and alerts staff if the intent could move money. Work still open after `INTENT_STUCK_AFTER` raises an `intent_stuck` alert.
- **Stuck fee holds**: a fee hold the releaser cannot give back raises a `fee_hold_stuck` alert once a day.
- **One bad row never blocks the rest**: the payout dispatcher and the return poster record each row they fail on in `work_backoff` and skip it until its wait (30 seconds, doubling, at most `WORK_BACKOFF_MAX`, default 5 minutes, plus jitter) is over, so their batches fill with rows that can run. A success clears the row.
- **Shutdown**: on SIGTERM, `/readyz` answers 503 straight away. No new worker round starts, and the server keeps serving for `DRAIN_DELAY` before it stops. A round already running gets half of `SHUTDOWN_TIMEOUT` to finish, so a send is not cut in half. Whatever is still open is settled through its intent row on the next start.
- **Probes**: `/readyz` is red while draining or when the database does not answer. `/livez` only says the process is up.
- **Timeouts**: every outside call has one: Privy 30s, Circle Iris and Hyperliquid `HYPERLIQUID_HTTP_TIMEOUT`, `EVM_RPC_TIMEOUT`, and `SOLANA_HTTP_TIMEOUT`. Only idempotent reads fail over or retry inside a client. Sends are retried by their worker under the same idempotency key.

### Tests

```sh
POSTGRES_TEST_DSN='postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable' make test
```

Each test gets its own database with 001 and 002 applied and runs the code under test as login roles in `uf_app` and `uf_platform`. Suites that post call `testdb.LedgerBalanced`, which fails unless every unit's entries net to zero.

## Contributing

This is a private EntrypointLabs repository and does not take outside contributions.

Team members push to `main` only after the checks CI runs pass locally. Run them from this folder, with `ultrafinance-kit` beside it:

```sh
make swagger                 # docs/ must be unchanged afterwards
go build ./...
go vet ./...
POSTGRES_TEST_DSN='postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable' go test -count=1 -p 1 ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
(cd .. && docker build -f ultrafinance-wallet-service/Dockerfile -t ultrafinance-wallet-service:ci .)
```

## License

Proprietary. Copyright (c) 2026 EntrypointLabs. All rights reserved.

UltraFinance is a commercial product. You may not copy, modify, distribute or reuse this code, in whole or in part, without written permission from EntrypointLabs. See [LICENSE](LICENSE) for the full terms.
