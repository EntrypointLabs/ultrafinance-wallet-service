# Sandbox setup and smoke run

The order to bring up a testnet (sandbox) wallet service and prove the money
flows with `walletsmoke`. Sandbox is its own deployment and database: Base
Sepolia, Solana devnet, HyperEVM testnet and Hyperliquid testnet. Never point
any of this at mainnet credentials.

Staff routes are under `/admin/v1` and take a staff JWT. Business routes are
under `/v1` and take a secret API key. Both go in `Authorization: Bearer ...`.
Amounts are strings of whole base units (1 USDC = `"1000000"`).

## 1. Database

1. Run the vendoring service migrations first (`make migrate` in
   `ultrafinance-vendoring-service`). The wallet tables read from them.
2. Run the wallet migrations with `CHAIN_NETWORK=testnet`
   (`make migrate` in `ultrafinance-wallet-service`). This also seeds the
   chain and asset rows for testnet. It logs in as `MIGRATE_POSTGRES_USER`,
   a role that can create roles and change table owners.
3. The service itself logs in as a member of `uf_app`; staff routes use a
   second login in `uf_platform`; reconciliation uses one in `uf_reconciler`.
   The service refuses to start as a superuser, a table owner, or a member of
   `ledger_owner` or `uf_platform`.
4. Note the asset ids of USDC on base and solana (`select id, chain_id, symbol
   from asset`); payouts and float rules need them.

## 2. Settings

Fill `.env` from `.env.example` with testnet values: `CHAIN_NETWORK=testnet`,
the RPC URLs, the Privy sandbox app id, secret and authorization key, the
Hyperliquid testnet API URL, the Circle sandbox Iris URL and the Squads create
key secret (32 bytes or more). `REDIS_BUSINESS_ADDRS` is optional on testnet (rate
limits are then counted per replica) and required on mainnet. Start the
service and check `GET /readyz`.

## 3. Platform setup (staff, in this order)

Wallet creation and policy changes need an `Idempotency-Key` header; reuse the
same key when retrying.

1. Reserves, one per chain:
   `POST /admin/v1/platform/reserves` with `chain_id` (`base` or `solana`),
   `label`, `deploy_salt`, `threshold: 2` and the three `signers`
   (label, address, device). The reply carries `safe_deploy` (Base: a factory
   call a signer submits) or `squads_create` (Solana: a transaction for signer 1
   to sign and send, as fee payer).
2. After the deploy lands: `POST /admin/v1/platform/reserves/{id}/activate`.
   It reads owners and threshold back from the chain and refuses a mismatch.
3. Tills and gas wallets: `POST /admin/v1/platform/wallets` with
   `role` (`till` or `gas`), `chain_id` and `label`, for till on `base`,
   `solana` and `hypercore`, and gas on `base` and `hyperevm`. For business
   trading fees, also one wallet with `role` `builder` on `hypercore` (only one
   may exist, on no other chain).
4. Policies: `POST /admin/v1/platform/wallets/{id}/policy` for each till and gas
   wallet (recipients, caps, and the CCTP routes). The Base till's policy can
   only be applied once the Base reserve is active; it always restricts
   spending-limit pulls to the till itself. A wallet becomes `active` only when
   its policy is applied. Apply the HyperCore and Solana tills first, because
   CCTP routes may only name our own tills:
   - Base till: the policy always allows a 0 ETH send to the till itself
     (used only to fill a stuck nonce) and receiving CCTP mints from Circle's
     MessageTransmitter; our code check refuses any data on the self-send and
     any call we do not build. `cctp_destinations` lists `{chain_id, address}` of the HyperCore
     and Solana tills, and `daily_cap` is then required. Each burn rule pins
     Circle's domain, the mint recipient, the caller that may mint and, into
     HyperCore, the exact forwarding hook; burns count against their own daily
     aggregations.
   - HyperCore till: `cctp_withdrawals` lists the Base (and Solana) till, so
     `sendToEvmWithData` can only reach them, with the exact recipient and hook.
   - Solana till: Circle's TokenMessengerMinter is refused in `extra_programs`
     unless `PRIVY_SOLANA_TILL_CCTP_BURNS=true`. Privy can only allow a Solana
     program wholesale, so with it on our code check is the only control on a
     Solana till's burns: before every signature it pins each burn to one of
     our live tills and counts it against the till's caps.
   - Builder: no recipients (its policy names the HyperCore till itself, so
     apply it after the HyperCore till exists, and again if a HyperCore till is
     added or retired). Then render the customer wallet policy again with
     the builder's address and the `BUILDER_MAX_FEE_TENTH_BPS` rate and update
     it in Privy (PRODUCTION.md, section 5), or every builder approval is
     refused.
5. Spending limits: `POST /admin/v1/platform/spending-limits` with
   `till_wallet_id`, `asset_id`, `amount`, `period_seconds` (86400 for a day).
   The reply carries the reserve transaction (`safe_proposal` or
   `squads_proposal`) that two signers must approve and execute. Then
   `POST /admin/v1/platform/spending-limits/{id}/sync` until it is `active`.
6. Float rules: `PUT /admin/v1/platform/wallets/{till_id}/float-rules/{asset_id}`
   with `source_wallet_id` (the reserve on the same chain; the Base till for the
   HyperCore till), `low_water`, `target`, and optional `high_water`,
   `max_per_transfer` and `max_per_day`. Our code enforces those two caps
   before every till signature, on all three tills. Above `high_water` the
   surplus goes back down to `target`: a Base or Solana till straight to its
   reserve (the till's Privy allowlist must include the reserve), the HyperCore
   till to the Base till, whose own ceiling sends it on to the reserve.

## 4. Fund the sandbox

1. Send testnet USDC to the Base and Solana reserves (Circle's testnet faucet).
   Book it with `POST /admin/v1/ledger/equity-contributions` (needs an
   `Idempotency-Key`), so the ledger knows the reserve holds it.
2. Send native coin for fees: Base Sepolia ETH to the Base till, the Base gas
   wallet and every Base deposit address (sweeps pay their own gas today);
   devnet SOL to the Solana till and Solana deposit addresses; HYPE on HyperEVM
   testnet if the HyperEVM gas wallet is used.
   If you test business trading fees, also put at least 100 USDC into the
   builder's Hyperliquid perps account: the venue accepts a builder only while
   it holds that much. To test a sweep, record that funding as an equity
   contribution (`POST /admin/v1/ledger/equity-contributions`) and add a few
   USDC more, then `POST /admin/v1/builder/sweeps` with an amount that leaves
   100 USDC behind; it should land in the HyperCore till and leave
   reconciliation matched.
3. Nothing to do for CCTP approvals: applying a Base till policy with
   `cctp_destinations` approves Circle's TokenMessengerV2 once, without a cap,
   from the till itself (the native coin from step 2 pays for it, so fund the
   till before applying its policy).

## 5. A test business

In the vendoring service: create the organization and app, set it live, create a
secret API key (wallet routes refuse publishable keys) with `treasury:read`,
`treasury:write`, `allocations:write`, `movements:read`,
`payouts:read`, `payouts:write` and `ledger:read` (add `referral:read` and
`referral:write` to try referrals), and create one active customer. Note the
customer id.

The routing service signs customers' trades through
`POST /internal/v1/apps/{app_id}/customers/{id}/hyperliquid/sign`; its service
token needs `wallet:read` and `hyperliquid:sign`. Give `hyperliquid:sign` to no
other service. Trades are held to the business's rules: approve and switch on
perps for the app, list each Hyperliquid market in `market` with the venue's
coin name as `symbol` (for example `BTC`), and enable it in `app_market`. An
opening order while the account's leverage is above the cap is refused with
`422 leverage_above_cap` and the cap in `X-Leverage-Cap`; the routing service
then lowers the leverage and signs again. It finds the customer behind an
account with `GET /internal/v1/hyperliquid/accounts/{address}`, which also
returns the `builder` and fee the account's orders must carry once the business
has saved a trading fee in the console and the approval worker has approved the
builder for that account.

## 6. Run walletsmoke

```sh
export WALLETSMOKE_API_KEY=uf_sk_test_...
export WALLETSMOKE_STAFF_TOKEN=eyJ...
go run ./cmd/walletsmoke \
  --url https://wallet.sandbox.example \
  --network testnet \
  --run-id first-run \
  --customer-id <customer uuid> \
  --amount 2000000 \
  --payout-destination <destination id> --payout-asset-id <USDC id on base>
```

The tool prints the business's Base deposit address and waits until the
treasury holds enough. Send testnet USDC there. Then it allocates, waits for the
HyperCore funding, checks the balance, deallocates, and reads the payout
destination. API keys may not add destinations: add a USDC destination on Base
in the vendoring console first and pass its id. A new destination is usable only
24 hours later: a run inside that wait stops there (or skips the payout with
`--skip-wait`). Run again with the same
`--run-id` after the wait; every earlier write is returned, not repeated, and
the payout goes out. Finally it reads the ledger and runs reconciliation,
failing on any open mismatch.

Exit codes: 0 every step passed, 1 a step failed (the line starting `FAIL`
says why), 2 the flags or environment were wrong.
