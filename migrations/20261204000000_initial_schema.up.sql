-- =============================================================================
-- UltraFinance wallet service: initial schema (002)
-- Wallets, movements, the chain reader, reconciliation, the signature record
-- and the ledger. Same database as the vendoring service's schema (001), which
-- must be applied first: this file reads app, customer, console_user,
-- platform_user and the market, fee and referral tables from it, and grants
-- the runtime roles what they need on the shared ones.
--
-- Money path
--   business  -> funds in fiat or USDC
--   reserve   -> UltraFinance 2-of-3 multisig: Safe on Base, Squads on Solana
--   tills     -> Privy wallets we sign for: Base, Solana, HyperCore
--   customers -> one Privy wallet and one venue account per end customer
--   back out  -> customer -> till -> reserve -> business, as fiat or USDC
-- USDC moves between chains over Circle CCTP. Nothing leaves the system except
-- a payout to a business or a withdrawal by the reserve itself.
--
-- Conventions (as in the vendoring schema)
--   Singular snake_case. Indexes are {table}_{column}_idx. Multi-column checks
--   are named. CHECK constraints, not enum types. timestamptz everywhere.
--   Row ids are UUIDv7. Amounts are whole base units (USDC has 6 decimals, so
--   1 USDC is 1000000) in numeric(78,0). Never float, never decimals.
--   Nothing is deleted. Statuses and timestamps record what happened.
--
-- Database rules exist on the ledger and the signature record. Outside them the
-- Go code owns state changes; a few triggers guard the rows ledger_post trusts,
-- and column grants (end of file) stop it rewriting addresses or payout details.
-- =============================================================================

-- -----------------------------------------------------------------------------
-- Customer wallets and venue accounts
-- -----------------------------------------------------------------------------
create table customer_wallet (
  app_id          int not null,
  id              uuid not null default uuidv7(),
  customer_id     uuid not null,
  privy_wallet_id text not null,
  chain_family    text not null check (chain_family in ('evm','solana')),
  address         text not null,
  status          text not null default 'active' check (status in ('active','archived')),
  archived_at     timestamptz,
  created_at      timestamptz not null default now(),
  primary key (app_id, id),
  foreign key (app_id, customer_id) references customer (app_id, id),
  unique (app_id, privy_wallet_id),
  unique (chain_family, address),
  constraint customer_wallet_archived_has_timestamp check ((status = 'archived') = (archived_at is not null)),
  constraint customer_wallet_evm_address_format check (chain_family <> 'evm' or address ~ '^0x[0-9a-f]{40}$')
);

create table venue_account (
  app_id               int not null,
  id                   uuid not null default uuidv7(),
  customer_id          uuid not null,
  venue                text not null check (venue ~ '^[a-z0-9_]{2,32}$'),
  account_address      text not null,
  agent_address        text,
  agent_key_ref        text,
  agent_key_expires_at timestamptz,
  agent_key_revoked_at timestamptz,
  activated_at         timestamptz,
  created_at           timestamptz not null default now(),
  updated_at           timestamptz not null default now(),
  primary key (app_id, id),
  foreign key (app_id, customer_id) references customer (app_id, id),
  unique (app_id, customer_id, venue),
  unique (venue, account_address),
  constraint venue_account_agent_address_has_key_ref check ((agent_address is null) = (agent_key_ref is null))
);
comment on table venue_account is
  'The customer''s own account on a venue (on Hyperliquid, their own address). agent_key_ref points at the trade-only key held in the signer''s own store. The key itself is never in this database.';

-- -----------------------------------------------------------------------------
-- Chains and assets
-- -----------------------------------------------------------------------------
create table chain (
  id                     text primary key check (id ~ '^[a-z0-9_]{2,32}$'),
  family                 text not null check (family in ('evm','solana','hypercore')),
  network                text not null check (network in ('mainnet','testnet')),
  evm_chain_id           bigint,
  cctp_domain            int,
  confirmations_required int not null check (confirmations_required >= 0),
  status                 text not null default 'active' check (status in ('active','paused','retired')),
  created_at             timestamptz not null default now(),
  updated_at             timestamptz not null default now(),
  constraint chain_evm_has_chain_id check ((family = 'evm') = (evm_chain_id is not null))
);
comment on table chain is
  'Every chain we touch. Production rows: base (CCTP domain 6), solana (5), hyperevm (19), hypercore (no domain of its own; CCTP reaches it through HyperEVM). The sandbox database holds the testnet equivalents.';

create table asset (
  id               int generated always as identity primary key,
  chain_id         text not null references chain (id),
  symbol           text not null,
  unit             text not null check (unit ~ '^[A-Z0-9]{2,12}$'),
  contract_address text,
  decimals         smallint not null check (decimals between 0 and 36),
  is_native        boolean not null default false,
  status           text not null default 'active' check (status in ('active','disabled')),
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now(),
  unique (id, chain_id),
  unique (id, unit),
  constraint asset_native_has_no_contract check (is_native = (contract_address is null))
);
comment on table asset is
  'USDC on each chain, plus each chain''s native coin for gas (ETH on Base, SOL on Solana, HYPE on HyperEVM). On HyperCore, contract_address holds the token index. unit groups the same money across chains: USDC on Base, Solana and HyperCore are three assets with one unit, USDC, and the ledger balances by unit.';

-- -----------------------------------------------------------------------------
-- Platform wallets. Ours, not any business's.
-- -----------------------------------------------------------------------------
create table platform_wallet (
  id              uuid primary key default uuidv7(),
  role            text not null check (role in ('reserve','till','gas','builder')),
  chain_id        text not null references chain (id),
  custody         text not null check (custody in ('safe','squads','privy')),
  label           text not null,
  address         text,
  privy_wallet_id text,
  threshold       smallint check (threshold > 0),
  deploy_salt     text,
  status          text not null default 'provisioning' check (status in ('provisioning','active','paused','retired')),
  paused_reason   text,
  activated_at    timestamptz,
  retired_at      timestamptz,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  unique (id, role, chain_id),
  constraint platform_wallet_reserve_is_multisig check ((role = 'reserve') = (custody in ('safe','squads'))),
  constraint platform_wallet_custody_fits_chain check (
    custody = 'privy'
    or (custody = 'safe' and chain_id not in ('solana','hypercore'))
    or (custody = 'squads' and chain_id = 'solana')),
  constraint platform_wallet_privy_has_id check ((custody = 'privy') = (privy_wallet_id is not null)),
  constraint platform_wallet_reserve_has_threshold check ((role = 'reserve') = (threshold is not null)),
  constraint platform_wallet_reserve_has_salt check (role <> 'reserve' or deploy_salt is not null),
  constraint platform_wallet_active_has_address check (status = 'provisioning' or address is not null),
  constraint platform_wallet_paused_has_reason check (status <> 'paused' or paused_reason is not null),
  constraint platform_wallet_retired_has_timestamp check ((status = 'retired') = (retired_at is not null)),
  constraint platform_wallet_builder_on_hypercore check (role <> 'builder' or (chain_id = 'hypercore' and custody = 'privy'))
);
comment on table platform_wallet is
  'Reserve: the 2-of-3 multisig that holds most of the money (Safe on Base, Squads on Solana). Till: a Privy wallet our system signs for, holding about a day of activity (Base, Solana, HyperCore). Gas: holds native coin to pay network fees. Several tills per chain are allowed; one is run at launch. deploy_salt makes the reserve address predictable, so a retried deployment finds the same multisig.';

create table platform_wallet_signer (
  id                 uuid primary key default uuidv7(),
  platform_wallet_id uuid not null references platform_wallet (id),
  label              text not null,
  signer_address     text not null,
  device             text not null check (device in ('hardware_wallet','mobile_wallet','other')),
  status             text not null default 'proposed' check (status in ('proposed','active','removed')),
  added_at           timestamptz,
  removed_at         timestamptz,
  changed_by         uuid not null references platform_user (id),
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  constraint platform_wallet_signer_active_has_timestamp check (status = 'proposed' or added_at is not null),
  constraint platform_wallet_signer_removed_has_timestamp check ((status = 'removed') = (removed_at is not null))
);
comment on table platform_wallet_signer is 'The three people who can sign for a reserve, and the address each signs with. We record the address only; the keys live on their devices.';

create table reserve_spending_limit (
  id                 uuid primary key default uuidv7(),
  chain_id           text not null,
  reserve_wallet_id  uuid not null,
  reserve_role       text not null default 'reserve' check (reserve_role = 'reserve'),
  till_wallet_id     uuid not null,
  till_role          text not null default 'till' check (till_role = 'till'),
  asset_id           int not null,
  amount             numeric(78,0) not null check (amount > 0),
  period_seconds     int not null check (period_seconds > 0),
  onchain_ref        text,
  status             text not null default 'proposed' check (status in ('proposed','active','revoked')),
  synced_at          timestamptz,
  drift_detected_at  timestamptz,
  revoked_at         timestamptz,
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  foreign key (reserve_wallet_id, reserve_role, chain_id) references platform_wallet (id, role, chain_id),
  foreign key (till_wallet_id, till_role, chain_id) references platform_wallet (id, role, chain_id),
  foreign key (asset_id, chain_id) references asset (id, chain_id),
  constraint reserve_spending_limit_active_is_onchain check (status <> 'active' or onchain_ref is not null),
  constraint reserve_spending_limit_revoked_has_timestamp check ((status = 'revoked') = (revoked_at is not null))
);
comment on table reserve_spending_limit is
  'The standing permission that lets a till pull from the reserve without signers: this much, per period, to this till only, on the same chain. Safe: Allowance Module. Squads: Spending Limits. The chain enforces it; this row is our record of it.';

create table till_float_rule (
  till_wallet_id     uuid not null,
  till_role          text not null default 'till' check (till_role = 'till'),
  chain_id           text not null,
  asset_id           int not null,
  source_wallet_id   uuid not null references platform_wallet (id),
  low_water          numeric(78,0) not null check (low_water >= 0),
  target             numeric(78,0) not null check (target > 0),
  max_per_transfer   numeric(78,0) check (max_per_transfer > 0),
  max_per_day        numeric(78,0) check (max_per_day > 0),
  changed_by         uuid not null references platform_user (id),
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  high_water         numeric(78,0),
  primary key (till_wallet_id, asset_id),
  foreign key (till_wallet_id, till_role, chain_id) references platform_wallet (id, role, chain_id),
  foreign key (asset_id, chain_id) references asset (id, chain_id),
  constraint till_float_rule_low_below_target check (low_water < target),
  constraint till_float_rule_not_self check (source_wallet_id <> till_wallet_id),
  constraint till_float_rule_high_above_target check (high_water is null or high_water > target)
);
comment on table till_float_rule is
  'How much a till holds. Below low_water it is refilled up to target from source_wallet_id: the reserve on the same chain, or another till over CCTP (the HyperCore till is refilled from the Base till). Above high_water the surplus goes back toward the reserve. The two max columns cap every till send; our code checks them under a lock before each till signature, on every chain, and on Base Privy enforces them too.';
comment on column till_float_rule.high_water is
  'Ceiling: above it the float worker sends the surplus down to target back toward the reserve. Null means no ceiling.';

create table wallet_nonce (
  chain_id   text not null references chain (id),
  address    text not null,
  next_nonce bigint not null default 0 check (next_nonce >= 0),
  updated_at timestamptz not null default now(),
  primary key (chain_id, address)
) with (fillfactor = 50);
comment on table wallet_nonce is 'Next transaction number for each EVM sending address. Taken under a row lock by one writer, so two sends never collide.';

create table platform_provider_call (
  id              uuid primary key default uuidv7(),
  provider        text not null check (provider in ('privy','hyperliquid','safe','squads','cctp','fiat','signer')),
  operation       text not null,
  idempotency_key text not null,
  request_hash    bytea not null,
  target_type     text,
  target_id       uuid,
  status          text not null default 'pending' check (status in ('pending','succeeded','failed','unknown')),
  provider_ref    text,
  attempts        int not null default 0,
  last_error      text,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  unique (provider, idempotency_key),
  constraint platform_provider_call_success_has_provider_ref check (status <> 'succeeded' or provider_ref is not null)
) with (fillfactor = 80);
comment on table platform_provider_call is
  'Intent first, for calls made on UltraFinance''s own behalf. The row is committed with the idempotency key before the call; a crash leaves it pending, the retry reuses the key, and the reconciler resolves anything left open.';

-- -----------------------------------------------------------------------------
-- Business money in and out
-- -----------------------------------------------------------------------------
create table business_deposit_address (
  app_id          int not null references app (app_id),
  id              uuid not null default uuidv7(),
  chain_id        text not null references chain (id),
  address         text not null,
  privy_wallet_id text not null,
  status          text not null default 'active' check (status in ('active','retired')),
  retired_at      timestamptz,
  created_at      timestamptz not null default now(),
  primary key (app_id, id),
  unique (chain_id, address),
  unique (privy_wallet_id),
  constraint business_deposit_address_retired_has_timestamp check ((status = 'retired') = (retired_at is not null))
);
comment on table business_deposit_address is
  'A USDC address a business can send to, to top up its treasury (Base or Solana). Arrivals are swept to the reserve. Anything else that arrives is recorded as unattributed and never credited automatically.';

create table payout_destination (
  app_id               int not null references app (app_id),
  id                   uuid not null default uuidv7(),
  kind                 text not null check (kind in ('bank','usdc')),
  label                text not null,
  chain_id             text references chain (id),
  address              text,
  provider             text,
  provider_account_ref text,
  status               text not null default 'pending' check (status in ('pending','active','removed')),
  requested_by         uuid not null references console_user (id),
  active_from          timestamptz not null default now() + interval '24 hours',
  removed_at           timestamptz,
  created_at           timestamptz not null default now(),
  updated_at           timestamptz not null default now(),
  primary key (app_id, id),
  constraint payout_destination_usdc_has_address check ((kind = 'usdc') = (chain_id is not null and address is not null)),
  constraint payout_destination_bank_has_provider check ((kind = 'bank') = (provider is not null and provider_account_ref is not null)),
  constraint payout_destination_removed_has_timestamp check ((status = 'removed') = (removed_at is not null)),
  constraint payout_destination_cooldown check (active_from >= created_at + interval '24 hours')
);
comment on table payout_destination is
  'Where a business can be paid back: a bank account (held by the fiat provider; we keep only its reference) or a USDC address. A new destination only becomes usable 24 hours after it is added, and owners are emailed. These are the only outside addresses money can ever go to.';

create table fiat_transfer (
  app_id                int not null references app (app_id),
  id                    uuid not null default uuidv7(),
  direction             text not null check (direction in ('in','out')),
  provider              text not null,
  provider_ref          text not null,
  currency              char(3) not null check (currency ~ '^[A-Z]{3}$'),
  fiat_amount_minor     bigint not null check (fiat_amount_minor > 0),
  asset_id              int references asset (id),
  usdc_amount           numeric(78,0) check (usdc_amount > 0),
  rate                  numeric(30,12) check (rate > 0),
  payout_destination_id uuid,
  status                text not null default 'pending' check (status in ('pending','processing','completed','failed','returned')),
  failure_code          text,
  completed_at          timestamptz,
  created_at            timestamptz not null default now(),
  updated_at            timestamptz not null default now(),
  primary key (app_id, id),
  unique (provider, provider_ref),
  foreign key (app_id, payout_destination_id) references payout_destination (app_id, id),
  constraint fiat_transfer_out_has_destination check ((direction = 'out') = (payout_destination_id is not null)),
  constraint fiat_transfer_completed_has_amounts check (status <> 'completed' or (usdc_amount is not null and asset_id is not null and completed_at is not null))
);
comment on table fiat_transfer is
  'Money crossing between a bank and USDC through a fiat provider, in either direction. provider_ref is the provider''s own id, so the same transfer reported twice is recorded once. The provider is not chosen yet; this table works for any.';

create table payout (
  app_id                int not null references app (app_id),
  id                    uuid not null default uuidv7(),
  payout_destination_id uuid not null,
  source                text not null check (source in ('treasury','fee_revenue')),
  asset_id              int not null references asset (id),
  amount                numeric(78,0) not null check (amount > 0),
  status                text not null default 'requested' check (status in ('requested','held','sending','completed','failed','cancelled')),
  idempotency_key       text not null,
  requested_by          uuid not null references console_user (id),
  fiat_transfer_id      uuid,
  failure_code          text,
  completed_at          timestamptz,
  closed_at             timestamptz,
  created_at            timestamptz not null default now(),
  updated_at            timestamptz not null default now(),
  primary key (app_id, id),
  unique (app_id, idempotency_key),
  foreign key (app_id, payout_destination_id) references payout_destination (app_id, id),
  foreign key (app_id, fiat_transfer_id) references fiat_transfer (app_id, id),
  constraint payout_completed_has_timestamp check ((status = 'completed') = (completed_at is not null)),
  constraint payout_closed_has_timestamp check ((status in ('completed','failed','cancelled')) = (closed_at is not null))
) with (fillfactor = 80);
comment on table payout is
  'A business asking for its money back, from its treasury or its fee revenue. The amount is moved to a held ledger account first, so it cannot be spent twice while the payout is in flight.';

-- -----------------------------------------------------------------------------
-- Movements: every on-chain transfer we make, and each step of it
-- -----------------------------------------------------------------------------
create table movement (
  id                         uuid primary key default uuidv7(),
  app_id                     int references app (app_id),
  customer_id                uuid,
  kind                       text not null check (kind in (
                               'deposit_sweep',       -- business deposit address to reserve
                               'reserve_to_till',     -- spending-limit pull, same chain
                               'till_rebalance',      -- till to till over CCTP
                               'fund_customer',       -- till to a customer wallet or venue account
                               'customer_to_venue',   -- customer wallet into their venue account
                               'venue_to_customer',   -- venue account back to their wallet
                               'customer_return',     -- customer back to a till
                               'till_to_reserve',     -- excess back to the reserve
                               'gas_top_up',          -- reserve or till to a gas wallet
                               'business_payout',     -- reserve to a payout destination
                               'reserve_withdrawal',  -- UltraFinance's own withdrawal
                               'unattributed_return',
                               'builder_sweep')),     -- builder wallet to the HyperCore till
  asset_id                   int not null references asset (id),
  amount                     numeric(78,0) not null check (amount > 0),
  route                      text not null check (route in ('same_chain','cctp_fast','cctp_standard','hypercore_action','fiat')),
  from_platform_wallet_id    uuid references platform_wallet (id),
  from_customer_wallet_id    uuid,
  from_venue_account_id      uuid,
  from_deposit_address_id    uuid,
  to_platform_wallet_id      uuid references platform_wallet (id),
  to_customer_wallet_id      uuid,
  to_venue_account_id        uuid,
  to_payout_destination_id   uuid,
  to_external_address        text,
  return_onchain_transfer_id uuid,
  status                     text not null default 'requested' check (status in ('requested','queued','in_progress','completed','failed','cancelled')),
  idempotency_key            text not null unique,
  payout_id                  uuid,
  onchain_transfer_id        uuid,
  failure_code               text,
  completed_at               timestamptz,
  created_at                 timestamptz not null default now(),
  updated_at                 timestamptz not null default now(),
  destination_chain_id       text references chain (id),
  foreign key (app_id, customer_id) references customer (app_id, id),
  foreign key (app_id, from_customer_wallet_id) references customer_wallet (app_id, id),
  foreign key (app_id, from_venue_account_id) references venue_account (app_id, id),
  foreign key (app_id, from_deposit_address_id) references business_deposit_address (app_id, id),
  foreign key (app_id, to_customer_wallet_id) references customer_wallet (app_id, id),
  foreign key (app_id, to_venue_account_id) references venue_account (app_id, id),
  foreign key (app_id, to_payout_destination_id) references payout_destination (app_id, id),
  foreign key (app_id, payout_id) references payout (app_id, id),
  constraint movement_one_source check (
    num_nonnulls(from_platform_wallet_id, from_customer_wallet_id, from_venue_account_id, from_deposit_address_id) = 1),
  constraint movement_one_destination check (
    num_nonnulls(to_platform_wallet_id, to_customer_wallet_id, to_venue_account_id, to_payout_destination_id, to_external_address) = 1),
  constraint movement_platform_kinds_have_no_app check (
    kind not in ('reserve_to_till','till_rebalance','till_to_reserve','gas_top_up','reserve_withdrawal','builder_sweep') or app_id is null),
  constraint movement_business_kinds_have_app check (
    kind not in ('deposit_sweep','fund_customer','customer_to_venue','venue_to_customer','customer_return','business_payout') or app_id is not null),
  constraint movement_customer_kinds_have_customer check (
    (kind in ('fund_customer','customer_to_venue','venue_to_customer','customer_return')) = (customer_id is not null)),
  constraint movement_outside_only_for_exits check (
    (to_payout_destination_id is null or kind = 'business_payout')
    and (to_external_address is null or kind in ('reserve_withdrawal','unattributed_return'))),
  constraint movement_return_goes_back_to_sender check (
    (kind = 'unattributed_return') = (return_onchain_transfer_id is not null and to_external_address is not null)),
  constraint movement_payout_has_destination check ((kind = 'business_payout') = (to_payout_destination_id is not null and payout_id is not null)),
  constraint movement_completed_has_timestamp check ((status = 'completed') = (completed_at is not null))
) with (fillfactor = 80);
comment on table movement is
  'One instruction to move coins from exactly one place to exactly one place. idempotency_key makes it safe to submit twice. Outside addresses are allowed only for business payouts, the reserve''s own withdrawals, and returning unattributed funds. A movement completes together with the ledger transaction that records it.';
comment on column movement.destination_chain_id is
  'The chain the movement must land on, set when it is created. Required by the HyperCore till signing check for CCTP withdrawals.';

create table movement_leg (
  id                        uuid primary key default uuidv7(),
  movement_id               uuid not null references movement (id),
  seq                       smallint not null check (seq > 0),
  attempt                   smallint not null default 1 check (attempt > 0),
  chain_id                  text not null references chain (id),
  action                    text not null check (action in (
                              'transfer','spending_limit_pull','cctp_burn','cctp_mint','hypercore_send','hypercore_withdraw','safe_execute','squads_execute')),
  signer_address            text not null,
  nonce                     bigint,
  tx_hash                   text,
  cctp_message_hash         text,
  attestation_status        text check (attestation_status in ('pending','complete','failed')),
  status                    text not null default 'pending' check (status in ('pending','signing','broadcast','confirmed','failed','replaced','dropped')),
  fee_asset_id              int references asset (id),
  fee_amount                numeric(78,0) check (fee_amount >= 0),
  error                     text,
  broadcast_at              timestamptz,
  confirmed_at              timestamptz,
  created_at                timestamptz not null default now(),
  updated_at                timestamptz not null default now(),
  solana_event_account      text,
  solana_event_reclaim_tx   text,
  solana_event_reclaimed_at timestamptz,
  prepare_failures          smallint not null default 0 check (prepare_failures >= 0),
  unique (movement_id, seq, attempt),
  constraint movement_leg_cctp_has_message check (action not in ('cctp_burn','cctp_mint') or status in ('pending','signing') or cctp_message_hash is not null),
  constraint movement_leg_confirmed_has_tx check ((status = 'confirmed') = (confirmed_at is not null and tx_hash is not null)),
  constraint movement_leg_fee_has_asset check ((fee_amount is null) = (fee_asset_id is null)),
  constraint movement_leg_event_only_on_burn check (solana_event_account is null or action = 'cctp_burn'),
  constraint movement_leg_reclaim_needs_event check (
    (solana_event_reclaim_tx is null and solana_event_reclaimed_at is null) or solana_event_account is not null)
) with (fillfactor = 80);
comment on table movement_leg is
  'Each step of a movement. A same-chain transfer has one leg; a CCTP transfer has a burn on the source chain and a mint on the destination. A retry is a new attempt row, so a stuck or replaced transaction stays on record. fee_amount is the gas actually paid, in the chain''s native coin.';
comment on column movement_leg.solana_event_account is
  'Solana burns only: the event account the burn created, whose rent comes back once Circle''s reclaim window has passed.';
comment on column movement_leg.prepare_failures is
  'How often this attempt failed to be built or signed before it was broadcast; past the limit the executor gives up on it.';

-- -----------------------------------------------------------------------------
-- Chain reader
-- -----------------------------------------------------------------------------
create table chain_cursor (
  chain_id        text primary key references chain (id),
  last_block      bigint not null check (last_block >= 0),
  last_block_hash text not null,
  updated_at      timestamptz not null default now()
) with (fillfactor = 50);
comment on table chain_cursor is 'How far the chain reader has read on each chain. On a reorg it steps back to the last block whose hash still matches.';

create table onchain_transfer (
  id                  uuid primary key default uuidv7(),
  chain_id            text not null references chain (id),
  tx_hash             text not null,
  event_index         int not null check (event_index >= 0),
  block_number        bigint not null,
  block_hash          text not null,
  token_address       text,
  asset_id            int references asset (id),
  amount              numeric(78,0) not null check (amount > 0),
  from_address        text not null,
  to_address          text not null,
  app_id              int references app (app_id),
  platform_wallet_id  uuid references platform_wallet (id),
  customer_wallet_id  uuid,
  deposit_address_id  uuid,
  movement_leg_id     uuid references movement_leg (id),
  attribution         text not null default 'pending' check (attribution in ('pending','matched','unattributed','claimed','returned','internal')),
  status              text not null default 'seen' check (status in ('seen','confirmed','reorged')),
  seen_at             timestamptz not null default now(),
  confirmed_at        timestamptz,
  updated_at          timestamptz not null default now(),
  unique (chain_id, tx_hash, event_index),
  foreign key (app_id, customer_wallet_id) references customer_wallet (app_id, id),
  foreign key (app_id, deposit_address_id) references business_deposit_address (app_id, id),
  constraint onchain_transfer_id_sender_key unique (id, from_address),
  constraint onchain_transfer_touches_one_of_ours check (
    num_nonnulls(platform_wallet_id, customer_wallet_id, deposit_address_id) = 1),
  constraint onchain_transfer_confirmed_has_timestamp check ((status = 'confirmed') = (confirmed_at is not null)),
  constraint onchain_transfer_unknown_token_unattributed check (asset_id is not null or attribution in ('pending','unattributed','returned'))
) with (fillfactor = 80);
comment on table onchain_transfer is
  'Every token transfer the chain reader saw touching one of our addresses, ours or not. Unique on chain, transaction and position, so the same transfer seen by a webhook and by a scan is stored once. matched: it belongs to one of our movement legs. unattributed: nobody asked for it (wrong token, wrong chain, unknown sender); it is held and shown to the business, never credited automatically.';
comment on column onchain_transfer.attribution is
  'pending: not decided yet. matched: one of our movement legs. unattributed: nobody asked for it. claimed or returned: staff settled an unattributed one. internal: between two of our addresses with no leg found; staff were alerted.';

-- movement and onchain_transfer point at each other, so these two links are added once both exist.
alter table movement add constraint movement_onchain_transfer_fk foreign key (onchain_transfer_id) references onchain_transfer (id);
alter table movement add constraint movement_return_to_sender_fk foreign key (return_onchain_transfer_id, to_external_address)
  references onchain_transfer (id, from_address);

-- -----------------------------------------------------------------------------
-- Reserve transactions waiting for the signers
-- -----------------------------------------------------------------------------
create table reserve_proposal (
  id                 uuid primary key default uuidv7(),
  movement_id        uuid unique references movement (id),
  platform_wallet_id uuid not null references platform_wallet (id),
  chain_id           text not null references chain (id),
  status             text not null default 'pending' check (status in ('pending','prepared','executed','completed','failed','void','abandoned')),
  safe_nonce         numeric(78,0),
  safe_tx_hash       text unique,
  squads_index       bigint,
  vault_message      bytea,
  execution_tx_hash  text,
  prepared_by        uuid references platform_user (id),
  failure_reason     text,
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  purpose            text not null default 'payout' check (purpose in ('payout','spending_limit','signer_change','cancel')),
  reference_id       uuid,
  constraint reserve_proposal_prepared_has_transaction check (
    status in ('pending','void','abandoned') or safe_tx_hash is not null or squads_index is not null),
  constraint reserve_proposal_executed_has_hash check (status <> 'executed' or execution_tx_hash is not null),
  constraint reserve_proposal_payout_has_movement check ((purpose = 'payout') = (movement_id is not null)),
  constraint reserve_proposal_other_has_reference check (purpose = 'payout' or reference_id is not null)
);
comment on table reserve_proposal is
  'Every reserve transaction we build for the signers: payouts (one per reserve-paid movement), spending-limit and signer changes, and cancellations. pending: payout waiting for staff to prepare it. prepared: built and waiting for signatures and execution. executed: staff recorded the Safe execution transaction, waiting for the worker to check it. abandoned: staff gave up on it; waiting for its nonce or index to be used. completed, failed, void: closed.';
comment on column reserve_proposal.reference_id is
  'What a non-payout transaction is for: the reserve_spending_limit, the platform_wallet_signer, or the reserve_proposal a cancel replaces.';

create table reserve_proposal_signature (
  reserve_proposal_id uuid not null references reserve_proposal (id),
  signer_address      text not null,
  signature           bytea,
  created_at          timestamptz not null default now(),
  primary key (reserve_proposal_id, signer_address)
);
comment on table reserve_proposal_signature is
  'One row per signer who approved a proposal. Safe rows carry the checked 65-byte signature; Squads rows have none, because the approval is read from the proposal account on chain.';

-- -----------------------------------------------------------------------------
-- Reconciliation
-- -----------------------------------------------------------------------------
create table reconciliation_run (
  id              uuid primary key default uuidv7(),
  scope           text not null check (scope in ('all','chain','wallet','app')),
  scope_ref       text,
  status          text not null default 'running' check (status in ('running','balanced','mismatch','failed')),
  started_at      timestamptz not null default now(),
  finished_at     timestamptz,
  idempotency_key text,
  constraint reconciliation_run_finished_has_timestamp check ((status = 'running') = (finished_at is null))
);

create table reconciliation_result (
  id                         uuid primary key default uuidv7(),
  reconciliation_run_id      uuid not null references reconciliation_run (id),
  ledger_account_id          uuid not null,
  chain_id                   text not null references chain (id),
  address                    text not null,
  asset_id                   int not null references asset (id),
  block_number               bigint not null,
  ledger_balance             numeric(78,0) not null,
  ledger_entry_seq           bigint not null,
  onchain_balance            numeric(78,0) not null,
  difference                 numeric(78,0) generated always as (onchain_balance - ledger_balance) stored,
  status                     text not null check (status in ('ok','mismatch','resolved')),
  resolved_by                uuid references platform_user (id),
  resolution_transaction_id  uuid,
  note                       text,
  created_at                 timestamptz not null default now(),
  updated_at                 timestamptz not null default now(),
  constraint reconciliation_result_ok_means_equal check ((status = 'ok') = (onchain_balance = ledger_balance)),
  constraint reconciliation_result_resolved_has_fix check (status <> 'resolved' or (resolved_by is not null and resolution_transaction_id is not null))
);
comment on table reconciliation_result is
  'One wallet, one asset, one block: what the ledger says against what the chain says. A mismatch pauses signing for the affected wallet and stays open until someone posts a correcting ledger transaction and links it here.';

create table reconciliation_skip (
  id                     uuid primary key default uuidv7(),
  reconciliation_run_id  uuid not null references reconciliation_run (id),
  ledger_account_id      uuid not null,
  reason                 text not null,
  created_at             timestamptz not null default now(),
  unique (reconciliation_run_id, ledger_account_id)
);
comment on table reconciliation_skip is
  'A holding a reconciliation run did not compare, and why: in flight, unbooked venue events, still moving, or a read that failed. Not a mismatch.';

-- -----------------------------------------------------------------------------
-- Ledger
--
-- Two kinds of account, so every coin has an owner and a location:
--   Who owns it (credit side): business treasury, business fee revenue,
--     money held for a payout or a fee, each customer's balance and token
--     holdings at cost, our revenue, and money nobody has claimed.
--   Where it sits (debit side): each wallet, each venue account, tokens in a
--     customer's wallet, and money in transit through CCTP or a fiat
--     provider. Plus our expenses.
-- Every ledger transaction balances per unit (USDC, ETH, SOL, HYPE): debits
-- equal credits. So for each unit, everything owed adds up to everything held,
-- whichever chains the coins are on. A CCTP transfer burns USDC on one chain
-- and mints it on another; both sides are unit USDC, so it balances.
--
-- How it is protected
--   Nobody writes ledger tables directly. A NOLOGIN role, ledger_owner, owns
--   them. The app posts through ledger_post(), which runs as that owner and
--   checks everything before it returns:
--     1. at least two entries, balancing per unit;
--     2. every account belongs to this business or to UltraFinance, never to
--        another business;
--     3. every line is allowed for this kind of transaction (posting rules);
--     4. money only enters a business's balances against a confirmed deposit,
--        a completed fiat transfer, a venue event or a staff-approved claim,
--        and only leaves toward a payout or a charge to us;
--     5. no balance goes below zero;
--     6. reversals, claims, adjustments and equity moves are staff only, and a
--        reversal must mirror the original exactly;
--     7. retrying with the same key returns the first result; reusing a key
--        for a different request is refused.
--   Triggers add what holds even for the owner's own code: nothing in the
--   ledger can be updated, deleted or truncated; entries can only be added
--   while their transaction is being posted; balances are kept by the ledger
--   alone; an account's identity never changes; nothing is posted into a
--   closed accounting period or the future.
--   Freezing, unfreezing and closing an account goes through
--   ledger_set_account_status(), staff only, with a reason that is logged.
--   Only a superuser can get around this. No runtime role may be one.
-- -----------------------------------------------------------------------------
create table ledger_account (
  id                   uuid primary key default uuidv7(),
  kind                 text not null check (kind in (
                         'business_treasury',         -- a business's spendable balance
                         'business_fee_revenue',      -- fees a business earned, paid out on request
                         'business_payout_held',      -- reserved for a payout in flight
                         'business_fee_held',         -- fees set aside before a business movement is signed
                         'customer_balance',          -- what a business has allocated to one customer
                         'platform_revenue',          -- what businesses paid us: gas and fee charges
                         'unattributed',              -- arrived, but nobody has claimed it
                         'wallet_holding',            -- coins sitting in one wallet
                         'venue_holding',             -- coins sitting in one venue account
                         'in_transit',                -- in CCTP or with a fiat provider
                         'platform_expense',          -- what we paid out: gas, venue activation fees, Circle fees
                         'platform_equity',           -- UltraFinance's own money: seed float, gas coins
                         'business_receivable',       -- what a business owes back after a fiat return
                         'reconciliation_difference', -- the counterpart of a correction after a mismatch
                         'customer_position',         -- a customer's Solana token holdings, at cost
                         'position_holding')),        -- those tokens sitting in the customer's wallet
  unit                 text not null,
  asset_id             int,
  app_id               int references app (app_id),
  customer_id          uuid,
  platform_wallet_id   uuid references platform_wallet (id),
  customer_wallet_id   uuid,
  deposit_address_id   uuid,
  venue_account_id     uuid,
  transit_route        text check (transit_route in ('cctp','fiat')),
  hold_source          text check (hold_source in ('treasury','fee_revenue')),
  normal_side          text not null check (normal_side in ('debit','credit')),
  floor                numeric(78,0) default 0,
  status               text not null default 'open' check (status in ('open','frozen','closed')),
  created_at           timestamptz not null default now(),
  updated_at           timestamptz not null default now(),
  unique (id, unit),
  foreign key (asset_id, unit) references asset (id, unit),
  foreign key (app_id, customer_id) references customer (app_id, id),
  foreign key (app_id, customer_wallet_id) references customer_wallet (app_id, id),
  foreign key (app_id, deposit_address_id) references business_deposit_address (app_id, id),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id),
  constraint ledger_account_side_fits_kind check (
    (normal_side = 'debit') = (kind in ('wallet_holding','venue_holding','in_transit','platform_expense','business_receivable',
      'reconciliation_difference','position_holding'))),
  constraint ledger_account_location_has_asset check (
    (kind in ('wallet_holding','venue_holding','in_transit')) = (asset_id is not null)),
  constraint ledger_account_floor_is_zero check (
    (kind = 'reconciliation_difference' and floor is null) or (kind <> 'reconciliation_difference' and floor = 0)),
  constraint ledger_account_business_kinds_have_app check (
    kind not in ('business_treasury','business_fee_revenue','business_payout_held','business_fee_held','customer_balance',
      'venue_holding','business_receivable','customer_position','position_holding') or app_id is not null),
  constraint ledger_account_platform_kinds_have_no_app check (
    kind not in ('platform_revenue','platform_expense','platform_equity','in_transit','reconciliation_difference') or app_id is null),
  constraint ledger_account_customer_balance_has_customer check (
    (kind in ('customer_balance','customer_position','position_holding')) = (customer_id is not null)),
  constraint ledger_account_wallet_holding_has_one_wallet check (
    (kind = 'wallet_holding') = (num_nonnulls(platform_wallet_id, customer_wallet_id, deposit_address_id) = 1)
    and (kind = 'wallet_holding' or num_nonnulls(platform_wallet_id, customer_wallet_id, deposit_address_id) = 0)),
  constraint ledger_account_wallet_app_matches check (
    kind <> 'wallet_holding' or (platform_wallet_id is not null) = (app_id is null)),
  constraint ledger_account_venue_has_venue check ((kind = 'venue_holding') = (venue_account_id is not null)),
  constraint ledger_account_transit_has_route check ((kind = 'in_transit') = (transit_route is not null)),
  constraint ledger_account_hold_has_source check ((kind = 'business_payout_held') = (hold_source is not null))
);
comment on table ledger_account is
  'A bucket of one unit of money for one purpose. Owner accounts (treasury, fee revenue, held payouts, customer balances, our revenue and equity) hold a unit such as USDC, whatever chain the coins are on. Location accounts (wallets, venue accounts, in transit) also name the exact chain asset. app_id is empty only for our own accounts and our own wallets. unattributed may carry an app when the funds arrived at that business''s deposit address.';

create table ledger_transaction (
  id                      uuid primary key default uuidv7(),
  seq                     bigint generated always as identity unique,
  kind                    text not null check (kind in (
                            'business_deposit',        -- USDC arrived at a business deposit address
                            'fiat_deposit',            -- fiat converted and credited to a treasury
                            'deposit_sweep',           -- deposit address to reserve
                            'allocate',                -- business treasury to a customer
                            'deallocate',              -- customer back to the business treasury
                            'fund_customer',           -- coins moved from a till to a customer
                            'venue_transfer',          -- coins moved between a customer wallet and their venue account
                            'customer_return',         -- coins moved from a customer back to a till
                            'trade_settlement',        -- profit or loss realised on a venue
                            'venue_fee',               -- fee charged by the venue
                            'business_fee',            -- fee a business charged its customer
                            'gas_charge',              -- gas charged to a business treasury
                            'gas_spend',               -- gas we actually paid, in native coin
                            'activation_fee',          -- Hyperliquid account activation
                            'reserve_refill',          -- reserve to till
                            'till_rebalance',          -- till to till over CCTP
                            'till_return',             -- till to reserve
                            'gas_top_up',              -- funding a gas wallet
                            'transit_send',            -- left a wallet into CCTP or a fiat provider
                            'transit_receive',         -- arrived out of CCTP or a fiat provider
                            'payout_hold',             -- reserve funds for a payout
                            'payout_release',          -- payout failed or cancelled, funds back
                            'payout_complete',         -- payout left the system
                            'unattributed_receipt',    -- funds nobody claimed arrived
                            'unattributed_claim',      -- unclaimed funds credited after review
                            'unattributed_return',     -- unclaimed funds sent back
                            'reserve_withdrawal',      -- UltraFinance's own withdrawal
                            'circle_fee',              -- Circle's fast-transfer fee on a CCTP mint
                            'fee_charge',              -- any platform cost recharged to a business treasury
                            'fiat_return',             -- a bank returned a fiat deposit after it was credited
                            'equity_contribution',     -- UltraFinance putting its own money in
                            'reconciliation_adjustment',
                            'reversal',
                            'fee_hold',                -- a fee set aside from the treasury before signing
                            'fee_release',             -- what is left of a fee hold, back to the treasury
                            'referral_reward',         -- a business's own money paid to a customer for a referral
                            'builder_sweep',           -- builder wallet to the HyperCore till
                            'position_cost')),         -- cost moved into or out of a customer's token holdings
  app_id                  int references app (app_id),
  customer_id             uuid,
  idempotency_key         text not null unique,
  request_hash            bytea not null,
  movement_id             uuid references movement (id),
  payout_id               uuid,
  fiat_transfer_id        uuid,
  onchain_transfer_id     uuid references onchain_transfer (id),
  reverses_transaction_id uuid references ledger_transaction (id),
  actor_type              text not null check (actor_type in ('console_user','api_key','platform_user','system')),
  actor_id                text,
  reason_code             text,
  external_ref            text,
  rate                    numeric(38,18) check (rate > 0),
  rate_source             text,
  effective_at            timestamptz not null,
  created_xid             xid8 not null default pg_current_xact_id(),
  created_at              timestamptz not null default now(),
  foreign key (app_id, customer_id) references customer (app_id, id),
  foreign key (app_id, payout_id) references payout (app_id, id),
  foreign key (app_id, fiat_transfer_id) references fiat_transfer (app_id, id),
  constraint ledger_transaction_reversal_points_back check ((kind = 'reversal') = (reverses_transaction_id is not null)),
  constraint ledger_transaction_manual_has_reason check (
    kind not in ('reversal','reconciliation_adjustment','unattributed_claim') or (reason_code is not null and actor_type = 'platform_user')),
  constraint ledger_transaction_not_self_reversal check (reverses_transaction_id <> id),
  constraint ledger_transaction_charge_has_rate check (kind not in ('gas_charge','fee_charge') or (rate is not null and rate_source is not null))
);
comment on table ledger_transaction is
  'One business event, posted once. idempotency_key makes posting safe to retry. external_ref holds the source''s own id (a Hyperliquid fill or funding id, a provider reference) and is unique per kind. Trading results are posted as realised events from the venue''s own records, never as unrealised profit. rate and rate_source record the price used when a cost paid in one unit (gas in ETH) is charged in another (USDC). A transaction is reversed at most once, by a new transaction that points back at it.';

create table ledger_entry (
  seq                   bigint generated always as identity primary key,
  ledger_transaction_id uuid not null references ledger_transaction (id),
  ledger_account_id     uuid not null,
  unit                  text not null,
  direction             text not null check (direction in ('debit','credit')),
  amount                numeric(78,0) not null check (amount > 0),
  movement_id           uuid references movement (id),
  effective_at          timestamptz not null,
  balance_after         numeric(78,0) not null,
  created_at            timestamptz not null default now(),
  foreign key (ledger_account_id, unit) references ledger_account (id, unit)
);
comment on table ledger_entry is
  'One side of a transaction. seq is the key: it orders every entry and is what a future RANGE partition would split on. Amounts are always positive; direction says which side. The foreign key includes unit, so an entry can never land on an account of a different unit. effective_at and balance_after are filled in by the database, so a statement or an as-of balance is a single index read. movement_id ties in-transit entries to the transfer they belong to, so a stuck CCTP burn shows up as a movement whose transit does not net to zero.';

create table account_balance (
  ledger_account_id uuid primary key,
  unit              text not null,
  balance           numeric(78,0) not null default 0,
  floor             numeric(78,0),
  last_entry_seq    bigint not null,
  version           bigint not null default 1,
  updated_at        timestamptz not null default now(),
  foreign key (ledger_account_id, unit) references ledger_account (id, unit)
) with (fillfactor = 50);
comment on table account_balance is
  'Running balance per account, written only by the ledger''s own trigger in the same transaction as the entries. Positive means the normal state: coins held for a location, money owed for an owner. Nobody can write to it directly.';

create table ledger_checkpoint (
  id            bigint generated always as identity primary key,
  from_seq      bigint not null,
  to_seq        bigint not null unique,
  entry_count   bigint not null check (entry_count >= 0),
  digest        bytea not null,
  prev_digest   bytea,
  anchored_at   timestamptz,
  anchor_ref    text,
  created_at    timestamptz not null default now(),
  constraint ledger_checkpoint_range_valid check (to_seq >= from_seq)
);
comment on table ledger_checkpoint is
  'Tamper evidence. A scheduled job hashes every entry from from_seq to to_seq in order, together with its transaction header and account identity, chained to the previous digest, and copies the digest to write-once storage outside this database (anchor_ref). An independent verifier recomputes the chain from a replica and compares it with the anchors. seq has gaps (rolled-back posts) and is not commit order, so the job only covers entries whose ledger_transaction.created_xid is older than pg_snapshot_xmin(pg_current_snapshot()); nothing still in flight can be skipped.';

create table accounting_period (
  id         int generated always as identity primary key,
  starts_at  timestamptz not null,
  ends_at    timestamptz not null,
  status     text not null default 'open' check (status in ('open','closing','closed')),
  closed_by  uuid references platform_user (id),
  closed_at  timestamptz,
  created_at timestamptz not null default now(),
  constraint accounting_period_range_valid check (ends_at > starts_at),
  constraint accounting_period_closed_has_closer check ((status = 'closed') = (closed_at is not null and closed_by is not null))
);
comment on table accounting_period is 'Months (or any period) the books are closed for. Once closed, nothing can be posted with an effective_at inside it; a late correction is posted in the next open period.';

create table account_balance_snapshot (
  accounting_period_id int not null references accounting_period (id),
  ledger_account_id    uuid not null references ledger_account (id),
  balance              numeric(78,0) not null,
  last_entry_seq       bigint not null,
  created_at           timestamptz not null default now(),
  primary key (accounting_period_id, ledger_account_id)
);
comment on table account_balance_snapshot is 'Every account''s closing balance at the end of a closed period. The opening balance of the next period, and what an auditor signs off on.';

create table ledger_kind_rule (
  transaction_kind text primary key,
  owner_net        text not null check (owner_net in ('zero','negative','positive','any')),
  requires         text check (requires in ('onchain_transfer','fiat_transfer','payout','external_ref','reversal')),
  staff_only       boolean not null default false,
  business_only    boolean not null default false
);
comment on table ledger_kind_rule is
  'For each kind of ledger transaction: what it may do to a business''s own balances (owner_net, summed over treasury, fee revenue, held payouts, customer balances and receivables), what record it must point at, and whether only platform staff can post it. Money can only enter a business''s balances against a real deposit, a venue event or a staff-approved claim, and only leave toward us or a payout.';

create table ledger_posting_rule (
  transaction_kind text not null references ledger_kind_rule (transaction_kind),
  account_kind     text not null,
  direction        text not null check (direction in ('debit','credit')),
  primary key (transaction_kind, account_kind, direction)
);
comment on table ledger_posting_rule is 'Every (transaction kind, account kind, direction) the ledger accepts. Anything not listed is refused.';

create table ledger_account_status_change (
  id                uuid primary key default uuidv7(),
  ledger_account_id uuid not null references ledger_account (id),
  from_status       text not null,
  to_status         text not null,
  reason            text not null,
  changed_by        text not null,
  created_at        timestamptz not null default now()
);
comment on table ledger_account_status_change is 'Who froze, unfroze or closed an account, when and why. Written only by ledger_set_account_status.';

-- -----------------------------------------------------------------------------
-- Gas charges, venue settlement and worker backoff
-- -----------------------------------------------------------------------------
create table gas_charge_pending (
  movement_leg_id uuid primary key references movement_leg (id),
  app_id          int not null references app (app_id),
  fee_asset_id    int not null references asset (id),
  fee_amount      numeric(78,0) not null check (fee_amount > 0),
  created_at      timestamptz not null default now(),
  charged_at      timestamptz
);
comment on table gas_charge_pending is
  'Business gas that was paid but not yet charged, because no price source could price the native coin. One row per leg; charged_at is set in the same transaction as the gas_charge (or its recorded shortfall).';

create table venue_settlement_cursor (
  app_id           int not null,
  venue_account_id uuid not null,
  stream           text not null check (stream in ('fills','funding','ledger_updates','phoenix_trades','phoenix_collateral','phoenix_funding','solana_swaps')),
  synced_to_ms     bigint not null check (synced_to_ms >= 0),
  updated_at       timestamptz not null default now(),
  stalled_ref      text,
  stalled_error    text,
  stalled_at       timestamptz,
  primary key (app_id, venue_account_id, stream),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id),
  constraint venue_settlement_cursor_stall_ck
    check ((stalled_ref is null) = (stalled_at is null) and (stalled_ref is null) = (stalled_error is null))
);
comment on table venue_settlement_cursor is
  'Per venue account and stream (fills, funding, ledger_updates), the venue time in milliseconds of the newest event the settlement worker has posted. The next read starts there; posts are idempotent on the venue''s ids.';
comment on column venue_settlement_cursor.stalled_ref is
  'The venue event the ledger refused to post, followed by the account address; null while the stream runs.';

create table work_backoff (
  work_key        text primary key,
  attempts        int not null check (attempts > 0),
  next_attempt_at timestamptz not null,
  last_error      text,
  updated_at      timestamptz not null default now()
);
comment on table work_backoff is
  'Rows a background worker failed on, and when it may try each again. Workers skip a row whose next_attempt_at is in the future; a success deletes its row.';

-- -----------------------------------------------------------------------------
-- Trading limits, builder fees, referral rewards and Solana trading
-- -----------------------------------------------------------------------------
create table app_trading_limit (
  app_id                  int primary key references app (app_id),
  price_band_bps          int check (price_band_bps between 1 and 5000),
  sign_rps                double precision check (sign_rps > 0 and sign_rps <= 1000),
  sign_burst              int check (sign_burst between 1 and 10000),
  updated_by              uuid not null references platform_user (id),
  updated_at              timestamptz not null default now(),
  max_order_usdc          numeric(20,6) check (max_order_usdc > 0),
  max_daily_turnover_usdc numeric(20,6) check (max_daily_turnover_usdc > 0)
);
comment on table app_trading_limit is
  'Per business: the price band in basis points around the venue mid for customer orders, and the trade signing rate per second and burst. Null means the service default.';
comment on column app_trading_limit.max_order_usdc is
  'The most USDC one opening order may move on any venue: a Hyperliquid order''s size times its limit price, or what a Jupiter swap or World prediction spends. Null means the service default.';
comment on column app_trading_limit.max_daily_turnover_usdc is
  'The most USDC a customer''s signed orders may move in any 24 hours, on every venue together. Null means the service default.';

create table builder_approval (
  app_id             int not null,
  venue_account_id   uuid not null,
  customer_id        uuid not null,
  account_address    text not null,
  builder_address    text not null,
  max_fee_tenth_bps  int not null check (max_fee_tenth_bps between 1 and 1000),
  status             text not null default 'pending' check (status in ('pending','sent','approved','failed')),
  nonce              bigint check (nonce > 0),
  attempts           int not null default 0 check (attempts >= 0),
  last_error         text check (length(last_error) <= 1000),
  approved_at        timestamptz,
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  primary key (app_id, venue_account_id),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id),
  foreign key (app_id, customer_id) references customer (app_id, id),
  constraint builder_approval_approved_has_time check ((status = 'approved') = (approved_at is not null)),
  constraint builder_approval_sent_has_nonce check (status <> 'sent' or nonce is not null)
);
comment on table builder_approval is
  'One row per customer Hyperliquid account: whether its wallet approved our builder, for which builder address and up to what fee (tenths of a basis point). nonce is chosen and stored before the approval is signed, so a retry sends the same action; an account the venue already showed approved has none. An order may carry the builder fee only once its account is approved for the current builder at or above the fee.';

create table builder_sweep (
  id                uuid primary key default uuidv7(),
  movement_id       uuid not null unique references movement (id),
  idempotency_key   text not null unique check (length(idempotency_key) between 1 and 255),
  builder_wallet_id uuid not null references platform_wallet (id),
  till_wallet_id    uuid not null references platform_wallet (id),
  amount            numeric(78,0) not null check (amount > 0),
  reason_code       text not null check (length(reason_code) between 1 and 100),
  requested_by      uuid not null references platform_user (id),
  created_at        timestamptz not null default now()
);
comment on table builder_sweep is
  'One staff request to move USDC from the builder wallet to the HyperCore till. The movement row carries the send and its status; this row keeps who asked, why, and the retry key. Never updated or deleted.';

create table referral_reward (
  app_id                int not null references app (app_id),
  id                    uuid not null default uuidv7(),
  referral_id           uuid not null,
  recipient_customer_id uuid not null,
  recipient_role        text not null check (recipient_role in ('referrer','referee')),
  trigger               text not null check (trigger in ('signup','deposit','trade','fee_share')),
  source_ref            text not null,
  amount                numeric(78,0) not null check (amount >= 0),
  capped_from           numeric(78,0) check (capped_from > amount),
  settings_version      int not null,
  status                text not null default 'pending' check (status in ('pending','payable','paid','released','cancelled')),
  hold_until            timestamptz not null,
  pay_attempt           int not null default 0 check (pay_attempt >= 0),
  movement_id           uuid references movement (id),
  ledger_transaction_id uuid references ledger_transaction (id),
  paid_at               timestamptz,
  paid_ref              text check (length(paid_ref) <= 200),
  released_at           timestamptz,
  cancelled_at          timestamptz,
  cancel_reason         text check (cancel_reason in ('business','staff','referral_void','cap_reached','below_one_unit')),
  cancelled_by          text,
  created_at            timestamptz not null default now(),
  updated_at            timestamptz not null default now(),
  primary key (app_id, id),
  unique (app_id, referral_id, recipient_customer_id, trigger, source_ref),
  foreign key (app_id, referral_id) references referral (app_id, id),
  foreign key (app_id, recipient_customer_id) references customer (app_id, id),
  constraint referral_reward_cancelled_has_reason check ((status = 'cancelled') = (cancelled_at is not null and cancel_reason is not null)),
  constraint referral_reward_paid_has_time check (status <> 'paid' or paid_at is not null),
  constraint referral_reward_released_has_time check (status <> 'released' or released_at is not null)
);
comment on table referral_reward is
  'What one referral link earned for one event, and whether it was paid. Amounts are USDC base units. Never deleted; the unique key stops an event being rewarded twice.';
comment on column referral_reward.source_ref is
  'The event rewarded: the referral id for one-off bonuses (signup, first deposit, first trade), the business_fee ledger transaction id for a fee share.';
comment on column referral_reward.capped_from is
  'The amount before a cap cut it; null when no cap applied.';

create table solana_sign_request (
  app_id       int not null,
  customer_id  uuid not null,
  request_id   text not null check (length(request_id) between 1 and 255),
  venue        text not null check (venue in ('jupiter','phoenix','world','jupiter_pm')),
  message_hash bytea not null check (length(message_hash) = 32),
  created_at   timestamptz not null default now(),
  primary key (app_id, customer_id, request_id),
  foreign key (app_id, customer_id) references customer (app_id, id)
);
comment on table solana_sign_request is
  'One row per request id the routing service sent to have a customer''s Solana venue transaction signed, with the SHA-256 of the message it named. Never updated or deleted.';

create table solana_position (
  app_id      int not null,
  customer_id uuid not null,
  mint        text not null check (length(mint) between 32 and 44),
  quantity    numeric(78,0) not null check (quantity >= 0),
  cost        numeric(78,0) not null check (cost >= 0),
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now(),
  primary key (app_id, customer_id, mint),
  foreign key (app_id, customer_id) references customer (app_id, id)
);
comment on table solana_position is
  'One customer''s holding of one Solana token mint: the quantity in the mint''s base units and what it cost, in USDC base units. A sale releases cost by average cost. Each mint''s cost adds up to the customer''s customer_position balance.';

create table solana_trade (
  app_id           int not null,
  customer_id      uuid not null,
  signature        text not null check (length(signature) between 64 and 88),
  venue_account_id uuid not null,
  slot             bigint not null check (slot >= 0),
  usdc_change      numeric(78,0) not null,
  fee              numeric(78,0) not null check (fee >= 0),
  cost_change      numeric(78,0) not null,
  pnl              numeric(78,0) not null,
  created_at       timestamptz not null default now(),
  primary key (app_id, customer_id, signature),
  foreign key (app_id, customer_id) references customer (app_id, id),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id)
);
comment on table solana_trade is
  'One settled Solana transaction of a customer: the USDC it moved, our fee, the cost it moved into (positive) or out of (negative) the customer''s holdings and the realised pnl, all in USDC base units. Written once, in the same transaction as its ledger posts and position changes, so a signature is never settled twice. Never updated.';

-- -----------------------------------------------------------------------------
-- Signature record: every signature we make, every refusal to sign and every
-- reserve proposal we build. Rows are never changed or deleted, by any role:
-- corrections are new rows. Checkpoints hash the rows in seq order and are
-- copied to the write-once S3 bucket, like the ledger's.
-- -----------------------------------------------------------------------------
create table signature_record (
  seq              bigint generated always as identity primary key,
  id               uuid not null unique default uuidv7(),
  attempt_id       uuid not null,
  occurred_at      timestamptz not null default now(),
  app_id           int references app (app_id),
  chain_id         text references chain (id),
  wallet_address   text,
  wallet_kind      text not null check (wallet_kind in ('platform','deposit','customer')),
  purpose          text not null check (purpose in (
                     'trade','transfer','native_transfer','burn','mint','approve','pull','nonce_fill',
                     'usd_send','withdraw','evm_call','solana_tx','typed_data','reserve_proposal','builder_approval','builder_claim')),
  outcome          text not null check (outcome in ('attempted','signed','failed','refused','proposed')),
  reason_code      text,
  reason           text,
  movement_id      uuid,
  leg_id           uuid,
  customer_id      uuid,
  provider_call_id uuid,
  request_hash     bytea not null check (length(request_hash) = 32),
  summary          jsonb not null default '{}',
  signature        text,
  caller           text not null,
  request_id       text,
  refusal_window   timestamptz,
  constraint signature_record_signed_has_signature check (outcome <> 'signed' or (signature is not null and wallet_address is not null)),
  constraint signature_record_failure_has_reason check (outcome not in ('failed','refused') or reason is not null),
  constraint signature_record_refusal_has_window check ((outcome = 'refused') = (refusal_window is not null and reason_code is not null))
);
comment on table signature_record is
  'Append only. One row for every signature attempt (attempted, then signed or failed, linked by attempt_id), every refusal to sign (once per wallet, purpose and reason per five minutes) and every reserve proposal we build (proposed). request_hash is the SHA-256 of exactly what was or would be signed; summary is its decoded form. An attempted row with no outcome means the process stopped while Privy was signing, or, when a signed row has the same request_hash, that a retry was answered with the signature already recorded.';

create table signature_checkpoint (
  id            bigint generated always as identity primary key,
  from_seq      bigint not null,
  to_seq        bigint not null unique,
  entry_count   bigint not null check (entry_count >= 0),
  digest        bytea not null,
  prev_digest   bytea,
  anchored_at   timestamptz,
  anchor_ref    text,
  created_at    timestamptz not null default now(),
  constraint signature_checkpoint_range_valid check (to_seq >= from_seq)
);
comment on table signature_checkpoint is
  'Tamper evidence for signature_record, built exactly like ledger_checkpoint: each digest hashes the rows from from_seq to to_seq chained to the previous digest and is copied to write-once storage (anchor_ref).';

-- -----------------------------------------------------------------------------
-- Indexes
-- -----------------------------------------------------------------------------
create unique index customer_wallet_one_live_idx on customer_wallet (app_id, customer_id, chain_family) where status = 'active';
create index customer_wallet_customer_idx on customer_wallet (app_id, customer_id);

create unique index asset_chain_contract_idx on asset (chain_id, contract_address) nulls not distinct;
create index asset_chain_idx on asset (chain_id);

create unique index platform_wallet_chain_address_idx on platform_wallet (chain_id, address) where address is not null;
create unique index platform_wallet_privy_idx on platform_wallet (privy_wallet_id) where privy_wallet_id is not null;
create unique index platform_wallet_one_reserve_idx on platform_wallet (chain_id) where role = 'reserve' and status <> 'retired';
create unique index platform_wallet_one_builder_idx on platform_wallet (role) where role = 'builder' and status in ('provisioning','active','paused');
create unique index platform_wallet_signer_live_idx on platform_wallet_signer (platform_wallet_id, signer_address) where status <> 'removed';
create index platform_wallet_signer_changed_by_idx on platform_wallet_signer (changed_by);

create unique index reserve_spending_limit_live_idx on reserve_spending_limit (reserve_wallet_id, till_wallet_id, asset_id) where status <> 'revoked';
create index reserve_spending_limit_till_idx on reserve_spending_limit (till_wallet_id, till_role, chain_id);
create index reserve_spending_limit_asset_idx on reserve_spending_limit (asset_id, chain_id);
create index reserve_spending_limit_reserve_idx on reserve_spending_limit (reserve_wallet_id, reserve_role, chain_id);

create index till_float_rule_asset_idx on till_float_rule (asset_id, chain_id);
create index till_float_rule_till_idx on till_float_rule (till_wallet_id, till_role, chain_id);
create index till_float_rule_source_idx on till_float_rule (source_wallet_id);
create index till_float_rule_changed_by_idx on till_float_rule (changed_by);

create index platform_provider_call_open_idx on platform_provider_call (created_at) where status in ('pending','unknown');

create unique index business_deposit_address_live_idx on business_deposit_address (app_id, chain_id) where status = 'active';
create index business_deposit_address_chain_idx on business_deposit_address (chain_id);

create unique index payout_destination_usdc_live_idx on payout_destination (app_id, chain_id, address) where status <> 'removed';
create index payout_destination_chain_idx on payout_destination (chain_id) where chain_id is not null;

create index fiat_transfer_destination_idx on fiat_transfer (app_id, payout_destination_id) where payout_destination_id is not null;
create index fiat_transfer_asset_idx on fiat_transfer (asset_id) where asset_id is not null;
create index fiat_transfer_open_idx on fiat_transfer (created_at) where status in ('pending','processing');

create index payout_destination_idx on payout (app_id, payout_destination_id);
create index payout_fiat_idx on payout (app_id, fiat_transfer_id) where fiat_transfer_id is not null;
create index payout_asset_idx on payout (asset_id);
create index payout_requested_by_idx on payout (requested_by);
create index payout_open_idx on payout (created_at) where closed_at is null;

create index movement_open_idx on movement (created_at) where status not in ('completed','failed','cancelled');
create index movement_app_idx on movement (app_id, id) where app_id is not null;
create index movement_customer_idx on movement (app_id, customer_id, id) where customer_id is not null;
create index movement_from_platform_idx on movement (from_platform_wallet_id, id) where from_platform_wallet_id is not null;
create index movement_to_platform_idx on movement (to_platform_wallet_id, id) where to_platform_wallet_id is not null;
create index movement_from_customer_wallet_idx on movement (app_id, from_customer_wallet_id) where from_customer_wallet_id is not null;
create index movement_to_customer_wallet_idx on movement (app_id, to_customer_wallet_id) where to_customer_wallet_id is not null;
create index movement_payout_idx on movement (app_id, payout_id) where payout_id is not null;
create index movement_return_idx on movement (return_onchain_transfer_id) where return_onchain_transfer_id is not null;
create index movement_onchain_transfer_idx on movement (onchain_transfer_id) where onchain_transfer_id is not null;

create unique index movement_leg_tx_idx on movement_leg (chain_id, tx_hash) where tx_hash is not null;
create index movement_leg_open_idx on movement_leg (chain_id, created_at) where status in ('pending','signing','broadcast');
create index movement_leg_cctp_idx on movement_leg (cctp_message_hash) where cctp_message_hash is not null;
create index movement_leg_fee_asset_idx on movement_leg (fee_asset_id) where fee_asset_id is not null;
-- The gas worker pages through confirmed legs that paid a fee, in confirmation order.
create index movement_leg_fee_idx on movement_leg (confirmed_at, id) where status = 'confirmed' and fee_amount > 0;
create index movement_leg_event_unreclaimed_idx on movement_leg (confirmed_at)
  where solana_event_account is not null and solana_event_reclaimed_at is null;

create index onchain_transfer_unconfirmed_idx on onchain_transfer (chain_id, block_number) where status = 'seen';
create index onchain_transfer_unattributed_idx on onchain_transfer (app_id, seen_at) where attribution = 'unattributed';
create index onchain_transfer_internal_idx on onchain_transfer (chain_id, seen_at) where attribution = 'internal';
create index onchain_transfer_platform_wallet_idx on onchain_transfer (platform_wallet_id, id) where platform_wallet_id is not null;
create index onchain_transfer_customer_wallet_idx on onchain_transfer (app_id, customer_wallet_id, id) where customer_wallet_id is not null;
create index onchain_transfer_deposit_address_idx on onchain_transfer (app_id, deposit_address_id, id) where deposit_address_id is not null;
create index onchain_transfer_leg_idx on onchain_transfer (movement_leg_id) where movement_leg_id is not null;
create index onchain_transfer_asset_idx on onchain_transfer (asset_id) where asset_id is not null;

-- Safe nonces and Squads indexes run in order, so each is used by at most one live proposal per reserve.
create unique index reserve_proposal_safe_nonce_idx on reserve_proposal (platform_wallet_id, safe_nonce)
  where status in ('prepared','executed') and safe_nonce is not null;
create unique index reserve_proposal_squads_index_idx on reserve_proposal (platform_wallet_id, squads_index)
  where status in ('prepared','executed') and squads_index is not null;
create index reserve_proposal_open_idx on reserve_proposal (created_at) where status in ('pending','prepared','executed','abandoned');
create index reserve_proposal_prepared_by_idx on reserve_proposal (prepared_by) where prepared_by is not null;
create index reserve_proposal_reference_idx on reserve_proposal (purpose, reference_id) where reference_id is not null;

create index reconciliation_run_started_idx on reconciliation_run (started_at);
create unique index reconciliation_run_key_idx on reconciliation_run (idempotency_key) where idempotency_key is not null;
create index reconciliation_result_run_idx on reconciliation_result (reconciliation_run_id);
create index reconciliation_result_open_idx on reconciliation_result (created_at) where status = 'mismatch';
create index reconciliation_result_account_idx on reconciliation_result (ledger_account_id);
create index reconciliation_result_asset_idx on reconciliation_result (asset_id);
create index reconciliation_result_resolved_by_idx on reconciliation_result (resolved_by) where resolved_by is not null;
create index reconciliation_skip_account_idx on reconciliation_skip (ledger_account_id);

create unique index ledger_account_identity_idx on ledger_account
  (kind, unit, asset_id, app_id, customer_id, platform_wallet_id, customer_wallet_id, deposit_address_id, venue_account_id, transit_route, hold_source)
  nulls not distinct;
create index ledger_account_app_idx on ledger_account (app_id, kind) where app_id is not null;
create index ledger_account_customer_idx on ledger_account (app_id, customer_id) where customer_id is not null;
create index ledger_account_platform_wallet_idx on ledger_account (platform_wallet_id) where platform_wallet_id is not null;
create index ledger_account_customer_wallet_idx on ledger_account (app_id, customer_wallet_id) where customer_wallet_id is not null;
create index ledger_account_deposit_address_idx on ledger_account (app_id, deposit_address_id) where deposit_address_id is not null;
create index ledger_account_venue_idx on ledger_account (app_id, venue_account_id) where venue_account_id is not null;
create index ledger_account_asset_idx on ledger_account (asset_id, unit) where asset_id is not null;

create unique index ledger_transaction_reverses_idx on ledger_transaction (reverses_transaction_id) where reverses_transaction_id is not null;
create unique index ledger_transaction_external_ref_idx on ledger_transaction (kind, external_ref) where external_ref is not null;
create unique index ledger_transaction_onchain_once_idx on ledger_transaction (onchain_transfer_id, kind)
  where onchain_transfer_id is not null and kind in ('business_deposit','unattributed_receipt','unattributed_claim');
create unique index ledger_transaction_fiat_once_idx on ledger_transaction (fiat_transfer_id, kind)
  where fiat_transfer_id is not null and kind in ('fiat_deposit','fiat_return');
create unique index ledger_transaction_payout_once_idx on ledger_transaction (payout_id, kind)
  where payout_id is not null and kind in ('payout_hold','payout_release','payout_complete');
create index ledger_transaction_app_idx on ledger_transaction (app_id, seq) where app_id is not null;
create index ledger_transaction_customer_idx on ledger_transaction (app_id, customer_id, seq) where customer_id is not null;
create index ledger_transaction_movement_idx on ledger_transaction (movement_id) where movement_id is not null;
create index ledger_transaction_payout_idx on ledger_transaction (app_id, payout_id) where payout_id is not null;
create index ledger_transaction_fiat_idx on ledger_transaction (app_id, fiat_transfer_id) where fiat_transfer_id is not null;
create index ledger_transaction_onchain_idx on ledger_transaction (onchain_transfer_id) where onchain_transfer_id is not null;

create index ledger_entry_transaction_idx on ledger_entry (ledger_transaction_id);
create index ledger_entry_account_idx on ledger_entry (ledger_account_id, seq);
create index ledger_entry_account_effective_idx on ledger_entry (ledger_account_id, effective_at, seq);
create index ledger_entry_movement_idx on ledger_entry (movement_id) where movement_id is not null;

create unique index accounting_period_starts_idx on accounting_period (starts_at);
create index accounting_period_closed_by_idx on accounting_period (closed_by) where closed_by is not null;
create index account_balance_snapshot_account_idx on account_balance_snapshot (ledger_account_id);
create index ledger_account_status_change_account_idx on ledger_account_status_change (ledger_account_id);

create index gas_charge_pending_open_idx on gas_charge_pending (created_at, movement_leg_id) where charged_at is null;
create index gas_charge_pending_app_idx on gas_charge_pending (app_id);
create index gas_charge_pending_asset_idx on gas_charge_pending (fee_asset_id);
create index venue_settlement_cursor_stalled_idx on venue_settlement_cursor (stalled_at) where stalled_ref is not null;
create index work_backoff_next_attempt_idx on work_backoff (next_attempt_at);

create index builder_approval_open_idx on builder_approval (updated_at) where status <> 'approved';
create index builder_sweep_created_idx on builder_sweep (created_at);
create index referral_reward_due_idx on referral_reward (hold_until) where status in ('pending','payable');
create index referral_reward_recipient_idx on referral_reward (app_id, recipient_customer_id, created_at);
create index referral_reward_app_created_idx on referral_reward (app_id, created_at);
create unique index referral_reward_movement_idx on referral_reward (movement_id) where movement_id is not null;

-- One signed row per wallet, purpose and exact request: a replayed or retried signature adds nothing.
create unique index signature_record_signed_once_idx on signature_record (wallet_address, purpose, request_hash)
  where outcome = 'signed';
-- One attempted and at most one failed row per attempt.
create unique index signature_record_attempt_idx on signature_record (attempt_id, outcome)
  where outcome in ('attempted','failed');
-- Refusals are kept once per business, customer, wallet, purpose and reason in each five-minute window, so nobody can flood the record.
create unique index signature_record_refusal_idx on signature_record (app_id, customer_id, wallet_address, purpose, reason_code, refusal_window)
  nulls not distinct where outcome = 'refused';
create index signature_record_app_idx on signature_record (app_id, seq);
create index signature_record_customer_idx on signature_record (customer_id, seq) where customer_id is not null;
create index signature_record_wallet_idx on signature_record (wallet_address, seq);
create index signature_record_movement_idx on signature_record (movement_id) where movement_id is not null;
-- The signer sums each customer's signed trades over the last 24 hours against the daily turnover cap.
create index signature_record_trade_turnover_idx on signature_record (app_id, customer_id, occurred_at)
  where purpose = 'trade' and outcome = 'signed';

-- -----------------------------------------------------------------------------
-- Posting rules: which transaction kind may touch which account kind. Written
-- here, before the triggers that leave them to ledger_owner alone.
-- -----------------------------------------------------------------------------
insert into ledger_kind_rule (transaction_kind, owner_net, requires, staff_only, business_only) values
  ('business_deposit','positive','onchain_transfer',false,true),
  ('fiat_deposit','positive','fiat_transfer',false,true),
  ('deposit_sweep','zero',null,false,true),
  ('allocate','zero',null,false,true),
  ('deallocate','zero',null,false,true),
  ('fund_customer','zero',null,false,true),
  ('venue_transfer','zero',null,false,true),
  ('customer_return','zero',null,false,true),
  ('trade_settlement','any','external_ref',false,true),
  ('venue_fee','negative','external_ref',false,true),
  ('business_fee','zero',null,false,true),
  ('gas_charge','negative',null,false,true),
  ('fee_charge','negative',null,false,true),
  ('fee_hold','zero',null,false,true),
  ('fee_release','zero',null,false,true),
  ('referral_reward','zero',null,false,true),
  ('position_cost','zero','external_ref',false,true),
  ('gas_spend','zero',null,false,false),
  ('activation_fee','zero',null,false,false),
  ('circle_fee','zero',null,false,false),
  ('reserve_refill','zero',null,false,false),
  ('till_rebalance','zero',null,false,false),
  ('till_return','zero',null,false,false),
  ('gas_top_up','zero',null,false,false),
  ('transit_send','zero',null,false,false),
  ('transit_receive','zero',null,false,false),
  ('builder_sweep','zero',null,false,false),
  ('payout_hold','zero','payout',false,true),
  ('payout_release','zero','payout',false,true),
  ('payout_complete','negative','payout',false,true),
  ('fiat_return','negative','fiat_transfer',false,true),
  ('unattributed_receipt','zero','onchain_transfer',false,false),
  ('unattributed_claim','positive','onchain_transfer',true,true),
  ('unattributed_return','zero',null,true,false),
  ('equity_contribution','zero',null,true,false),
  ('reserve_withdrawal','zero',null,true,false),
  ('reconciliation_adjustment','zero',null,true,false),
  ('reversal','any','reversal',true,false);

-- Business money: what each kind may debit and credit.
insert into ledger_posting_rule (transaction_kind, account_kind, direction) values
  ('business_deposit','wallet_holding','debit'), ('business_deposit','business_treasury','credit'),
  ('fiat_deposit','wallet_holding','debit'), ('fiat_deposit','in_transit','debit'), ('fiat_deposit','business_treasury','credit'),
  ('deposit_sweep','wallet_holding','debit'), ('deposit_sweep','wallet_holding','credit'),
  ('deposit_sweep','in_transit','debit'), ('deposit_sweep','in_transit','credit'),
  ('allocate','business_treasury','debit'), ('allocate','customer_balance','credit'),
  ('deallocate','customer_balance','debit'), ('deallocate','business_treasury','credit'),
  ('business_fee','customer_balance','debit'), ('business_fee','business_fee_revenue','credit'),
  ('business_fee','venue_holding','credit'), ('business_fee','wallet_holding','debit'),
  ('gas_charge','business_treasury','debit'), ('gas_charge','business_fee_held','debit'), ('gas_charge','platform_revenue','credit'),
  ('fee_charge','business_treasury','debit'), ('fee_charge','business_fee_held','debit'), ('fee_charge','platform_revenue','credit'),
  ('fee_hold','business_treasury','debit'), ('fee_hold','business_fee_held','credit'),
  ('fee_release','business_fee_held','debit'), ('fee_release','business_treasury','credit'),
  ('referral_reward','business_fee_revenue','debit'), ('referral_reward','business_treasury','debit'), ('referral_reward','customer_balance','credit'),
  ('trade_settlement','venue_holding','debit'), ('trade_settlement','venue_holding','credit'),
  ('trade_settlement','customer_balance','debit'), ('trade_settlement','customer_balance','credit'),
  ('venue_fee','customer_balance','debit'), ('venue_fee','venue_holding','credit'),
  ('position_cost','customer_balance','debit'), ('position_cost','customer_balance','credit'),
  ('position_cost','customer_position','debit'), ('position_cost','customer_position','credit'),
  ('position_cost','position_holding','debit'), ('position_cost','position_holding','credit'),
  ('position_cost','venue_holding','debit'), ('position_cost','venue_holding','credit'),
  ('payout_hold','business_treasury','debit'), ('payout_hold','business_fee_revenue','debit'), ('payout_hold','business_payout_held','credit'),
  ('payout_release','business_payout_held','debit'), ('payout_release','business_treasury','credit'), ('payout_release','business_fee_revenue','credit'),
  ('payout_complete','business_payout_held','debit'), ('payout_complete','wallet_holding','credit'), ('payout_complete','in_transit','credit'),
  ('fiat_return','business_treasury','debit'), ('fiat_return','business_receivable','debit'),
  ('fiat_return','wallet_holding','credit'), ('fiat_return','in_transit','credit');

-- Our own money, unclaimed money and corrections.
insert into ledger_posting_rule (transaction_kind, account_kind, direction) values
  ('gas_spend','platform_expense','debit'), ('gas_spend','wallet_holding','credit'),
  ('activation_fee','platform_expense','debit'), ('activation_fee','venue_holding','credit'), ('activation_fee','wallet_holding','credit'),
  ('circle_fee','platform_expense','debit'), ('circle_fee','in_transit','credit'),
  ('unattributed_receipt','wallet_holding','debit'), ('unattributed_receipt','unattributed','credit'),
  ('unattributed_claim','unattributed','debit'), ('unattributed_claim','business_treasury','credit'),
  ('unattributed_return','unattributed','debit'), ('unattributed_return','wallet_holding','credit'), ('unattributed_return','in_transit','credit'),
  ('equity_contribution','wallet_holding','debit'), ('equity_contribution','platform_equity','credit'),
  ('reserve_withdrawal','platform_equity','debit'), ('reserve_withdrawal','platform_revenue','debit'), ('reserve_withdrawal','wallet_holding','credit'),
  ('reconciliation_adjustment','reconciliation_difference','debit'), ('reconciliation_adjustment','reconciliation_difference','credit'),
  ('reconciliation_adjustment','wallet_holding','debit'), ('reconciliation_adjustment','wallet_holding','credit'),
  ('reconciliation_adjustment','venue_holding','debit'), ('reconciliation_adjustment','venue_holding','credit'),
  ('reconciliation_adjustment','in_transit','debit'), ('reconciliation_adjustment','in_transit','credit'),
  ('reconciliation_adjustment','platform_equity','debit'), ('reconciliation_adjustment','platform_equity','credit'),
  ('reconciliation_adjustment','unattributed','credit');

-- Pure location moves: coins changing place, nobody's balance changing. Each
-- kind may debit and credit a wallet, a venue account or money in transit.
insert into ledger_posting_rule (transaction_kind, account_kind, direction) values
  ('fund_customer','wallet_holding','debit'), ('fund_customer','wallet_holding','credit'),
  ('fund_customer','venue_holding','debit'), ('fund_customer','venue_holding','credit'),
  ('fund_customer','in_transit','debit'), ('fund_customer','in_transit','credit'),
  ('fund_customer','platform_expense','debit'),
  ('venue_transfer','wallet_holding','debit'), ('venue_transfer','wallet_holding','credit'),
  ('venue_transfer','venue_holding','debit'), ('venue_transfer','venue_holding','credit'),
  ('venue_transfer','in_transit','debit'), ('venue_transfer','in_transit','credit'),
  ('customer_return','wallet_holding','debit'), ('customer_return','wallet_holding','credit'),
  ('customer_return','venue_holding','debit'), ('customer_return','venue_holding','credit'),
  ('customer_return','in_transit','debit'), ('customer_return','in_transit','credit'),
  ('reserve_refill','wallet_holding','debit'), ('reserve_refill','wallet_holding','credit'),
  ('reserve_refill','venue_holding','debit'), ('reserve_refill','venue_holding','credit'),
  ('reserve_refill','in_transit','debit'), ('reserve_refill','in_transit','credit'),
  ('till_rebalance','wallet_holding','debit'), ('till_rebalance','wallet_holding','credit'),
  ('till_rebalance','venue_holding','debit'), ('till_rebalance','venue_holding','credit'),
  ('till_rebalance','in_transit','debit'), ('till_rebalance','in_transit','credit'),
  ('till_return','wallet_holding','debit'), ('till_return','wallet_holding','credit'),
  ('till_return','venue_holding','debit'), ('till_return','venue_holding','credit'),
  ('till_return','in_transit','debit'), ('till_return','in_transit','credit'),
  ('gas_top_up','wallet_holding','debit'), ('gas_top_up','wallet_holding','credit'),
  ('gas_top_up','venue_holding','debit'), ('gas_top_up','venue_holding','credit'),
  ('gas_top_up','in_transit','debit'), ('gas_top_up','in_transit','credit'),
  ('transit_send','wallet_holding','debit'), ('transit_send','wallet_holding','credit'),
  ('transit_send','venue_holding','debit'), ('transit_send','venue_holding','credit'),
  ('transit_send','in_transit','debit'), ('transit_send','in_transit','credit'),
  ('transit_receive','wallet_holding','debit'), ('transit_receive','wallet_holding','credit'),
  ('transit_receive','venue_holding','debit'), ('transit_receive','venue_holding','credit'),
  ('transit_receive','in_transit','debit'), ('transit_receive','in_transit','credit'),
  ('transit_receive','platform_expense','debit'),
  ('builder_sweep','wallet_holding','debit'), ('builder_sweep','wallet_holding','credit');

-- -----------------------------------------------------------------------------
-- Ledger rules that hold for everyone except the table owner
--
-- Only the ledger's own owner role may write ledger tables. Runtime roles post
-- through ledger_post() and change account status through
-- ledger_set_account_status(), both of which run as that owner.
-- -----------------------------------------------------------------------------
create function ledger_owner_only() returns trigger language plpgsql as $$
begin
  if current_user <> 'ledger_owner' then
    raise exception '% on % is only possible through ledger_post()', tg_op, tg_table_name
      using errcode = 'insufficient_privilege';
  end if;
  return coalesce(new, old);
end $$;

create function ledger_forbid_change() returns trigger language plpgsql as $$
begin
  raise exception 'ledger history cannot be changed: % on % is not allowed', tg_op, tg_table_name
    using errcode = 'insufficient_privilege', hint = 'Post a reversing transaction instead.';
end $$;

create trigger ledger_transaction_owner_only before insert on ledger_transaction for each row execute function ledger_owner_only();
create trigger ledger_entry_owner_only       before insert on ledger_entry       for each row execute function ledger_owner_only();
create trigger account_balance_owner_only    before insert or update on account_balance for each row execute function ledger_owner_only();
create trigger ledger_account_status_change_owner_only before insert on ledger_account_status_change for each row execute function ledger_owner_only();

create trigger ledger_transaction_no_change before update or delete on ledger_transaction for each row execute function ledger_forbid_change();
create trigger ledger_entry_no_change       before update or delete on ledger_entry       for each row execute function ledger_forbid_change();
create trigger account_balance_no_delete    before delete on account_balance for each row execute function ledger_forbid_change();
create trigger ledger_account_status_change_no_change before update or delete on ledger_account_status_change for each row execute function ledger_forbid_change();
create trigger ledger_kind_rule_no_change   before insert or update or delete on ledger_kind_rule for each row execute function ledger_owner_only();
create trigger ledger_posting_rule_no_change before insert or update or delete on ledger_posting_rule for each row execute function ledger_owner_only();
create trigger ledger_transaction_no_truncate before truncate on ledger_transaction for each statement execute function ledger_forbid_change();
create trigger ledger_entry_no_truncate       before truncate on ledger_entry       for each statement execute function ledger_forbid_change();
create trigger account_balance_no_truncate    before truncate on account_balance    for each statement execute function ledger_forbid_change();
create trigger ledger_account_no_truncate     before truncate on ledger_account     for each statement execute function ledger_forbid_change();
create trigger ledger_checkpoint_no_truncate  before truncate on ledger_checkpoint  for each statement execute function ledger_forbid_change();
create trigger ledger_account_status_change_no_truncate before truncate on ledger_account_status_change for each statement execute function ledger_forbid_change();

create function ledger_checkpoint_guard() returns trigger language plpgsql as $$
begin
  if tg_op = 'DELETE' or old.anchored_at is not null
     or (new.id, new.from_seq, new.to_seq, new.entry_count, new.digest, new.prev_digest, new.created_at)
        is distinct from (old.id, old.from_seq, old.to_seq, old.entry_count, old.digest, old.prev_digest, old.created_at) then
    raise exception 'a checkpoint can only be stamped with its anchor, once' using errcode = 'insufficient_privilege';
  end if;
  return new;
end $$;
create trigger ledger_checkpoint_guard before update or delete on ledger_checkpoint for each row execute function ledger_checkpoint_guard();

create function ledger_transaction_stamp() returns trigger language plpgsql as $$
begin
  new.created_xid := pg_current_xact_id();
  if new.effective_at > now() + interval '5 minutes' then
    raise exception 'effective_at % is in the future', new.effective_at using errcode = 'check_violation';
  end if;
  perform pg_advisory_xact_lock_shared(hashtextextended('ledger:periods', 0));
  if exists (select 1 from accounting_period p
              where p.status <> 'open' and new.effective_at >= p.starts_at and new.effective_at < p.ends_at) then
    raise exception 'effective_at % falls in a closed accounting period; post it in the open period', new.effective_at
      using errcode = 'check_violation';
  end if;
  return new;
end $$;
create trigger ledger_transaction_stamp before insert on ledger_transaction for each row execute function ledger_transaction_stamp();

-- Accounts: identity fixed; status changes only through ledger_set_account_status.
create function ledger_account_guard() returns trigger language plpgsql as $$
begin
  if tg_op = 'DELETE' then
    raise exception 'ledger accounts cannot be deleted; close them instead' using errcode = 'insufficient_privilege';
  end if;
  if (new.id, new.kind, new.unit, new.asset_id, new.app_id, new.customer_id, new.platform_wallet_id, new.customer_wallet_id,
      new.deposit_address_id, new.venue_account_id, new.transit_route, new.hold_source, new.normal_side, new.floor, new.created_at)
     is distinct from
     (old.id, old.kind, old.unit, old.asset_id, old.app_id, old.customer_id, old.platform_wallet_id, old.customer_wallet_id,
      old.deposit_address_id, old.venue_account_id, old.transit_route, old.hold_source, old.normal_side, old.floor, old.created_at) then
    raise exception 'only the status of a ledger account can change' using errcode = 'insufficient_privilege';
  end if;
  if new.status is distinct from old.status and current_user <> 'ledger_owner' then
    raise exception 'account status changes only through ledger_set_account_status()' using errcode = 'insufficient_privilege';
  end if;
  new.updated_at := now();
  return new;
end $$;
create trigger ledger_account_guard before update or delete on ledger_account for each row execute function ledger_account_guard();

-- Each entry: keeps the running balance and stamps itself with it.
create function ledger_entry_apply() returns trigger language plpgsql as $$
declare
  v_xid       xid8;
  v_effective timestamptz;
  v_side      text;
  v_floor     numeric(78,0);
  v_delta     numeric(78,0);
begin
  select created_xid, effective_at into v_xid, v_effective from ledger_transaction where id = new.ledger_transaction_id;
  if v_xid is distinct from pg_current_xact_id() then
    raise exception 'entries can only be added while their ledger transaction is being posted' using errcode = 'insufficient_privilege';
  end if;
  select normal_side, floor into v_side, v_floor from ledger_account where id = new.ledger_account_id;
  v_delta := case when new.direction = v_side then new.amount else -new.amount end;
  insert into account_balance as b (ledger_account_id, unit, balance, floor, last_entry_seq)
  values (new.ledger_account_id, new.unit, v_delta, v_floor, new.seq)
  on conflict (ledger_account_id) do update
    set balance = b.balance + excluded.balance, last_entry_seq = excluded.last_entry_seq,
        version = b.version + 1, updated_at = now()
  returning b.balance into new.balance_after;
  new.effective_at := v_effective;
  return new;
end $$;
create trigger ledger_entry_apply before insert on ledger_entry for each row execute function ledger_entry_apply();

-- The only way to post
--
-- ledger_post(p jsonb) returns the ledger transaction id.
--   p = { "kind", "app_id", "customer_id", "idempotency_key", "movement_id",
--         "payout_id", "fiat_transfer_id", "onchain_transfer_id",
--         "reverses_transaction_id", "actor_type", "actor_id", "reason_code",
--         "external_ref", "rate", "rate_source", "effective_at",
--         "entries": [ { "account_id", "direction", "amount", "movement_id" }, ... ] }
-- Amounts are strings of whole base units. Units come from the accounts.
-- Entries are written in account order, so two posts touching the same
-- accounts lock them in the same order and cannot deadlock. Call it as the
-- last statement before commit: the balance rows it touches stay locked until
-- the transaction ends.
-- Everything is checked before it returns; nothing is checked later, so there
-- is no deferred step to switch off. Same key and same request returns the
-- original id; same key with a different request is refused.
create function ledger_post(p jsonb) returns uuid
language plpgsql security definer set search_path = pg_catalog, public, pg_temp as $$
declare
  v_id       uuid;
  v_hash     bytea := sha256(convert_to(p::text, 'UTF8'));
  v_kind     text := p->>'kind';
  v_app      int := nullif(p->>'app_id','')::int;
  v_rule     ledger_kind_rule;
  v_staff    boolean := pg_has_role(session_user, 'uf_platform', 'MEMBER');
  v_actor    text := p->>'actor_type';
  v_existing record;
  v_bad      text;
  v_net      numeric;
  v_src      numeric;
  v_n        int;
begin
  if v_kind is null or p->>'idempotency_key' is null or jsonb_typeof(p->'entries') <> 'array' then
    raise exception 'kind, idempotency_key and entries are required' using errcode = 'check_violation';
  end if;

  perform pg_advisory_xact_lock(hashtextextended('ledger:' || (p->>'idempotency_key'), 0));
  select id, request_hash into v_existing from ledger_transaction where idempotency_key = p->>'idempotency_key';
  if found then
    if v_existing.request_hash = v_hash then return v_existing.id; end if;
    raise exception 'idempotency key % was already used for a different request', p->>'idempotency_key' using errcode = 'unique_violation';
  end if;

  select * into v_rule from ledger_kind_rule where transaction_kind = v_kind;
  if not found then raise exception 'unknown ledger transaction kind %', v_kind using errcode = 'check_violation'; end if;
  if v_rule.staff_only and not v_staff then
    raise exception '% can only be posted by platform staff', v_kind using errcode = 'insufficient_privilege';
  end if;
  if v_actor = 'platform_user' and not v_staff then
    raise exception 'only platform staff can post as platform_user' using errcode = 'insufficient_privilege';
  end if;
  if v_rule.business_only and v_app is null then
    raise exception '% must belong to a business' , v_kind using errcode = 'check_violation';
  end if;

  insert into ledger_transaction (kind, app_id, customer_id, idempotency_key, request_hash, movement_id, payout_id,
    fiat_transfer_id, onchain_transfer_id, reverses_transaction_id, actor_type, actor_id, reason_code, external_ref,
    rate, rate_source, effective_at)
  values (v_kind, v_app, nullif(p->>'customer_id','')::uuid, p->>'idempotency_key', v_hash,
    nullif(p->>'movement_id','')::uuid, nullif(p->>'payout_id','')::uuid, nullif(p->>'fiat_transfer_id','')::uuid,
    nullif(p->>'onchain_transfer_id','')::uuid, nullif(p->>'reverses_transaction_id','')::uuid,
    case when v_rule.staff_only then 'platform_user' else coalesce(v_actor,'system') end,
    coalesce(p->>'actor_id', session_user::text), p->>'reason_code', p->>'external_ref',
    nullif(p->>'rate','')::numeric, p->>'rate_source', coalesce(nullif(p->>'effective_at','')::timestamptz, now()))
  returning id into v_id;

  -- Lock every account touched, in one order, so concurrent posts cannot deadlock
  -- and a freeze cannot slip in between the check and the write.
  perform 1 from ledger_account
   where id in (select (e->>'account_id')::uuid from jsonb_array_elements(p->'entries') e)
   order by id for share;
  select string_agg(id::text, ', ') into v_bad from ledger_account
   where id in (select (e->>'account_id')::uuid from jsonb_array_elements(p->'entries') e) and status <> 'open';
  if v_bad is not null then raise exception 'accounts not open: %', v_bad using errcode = 'check_violation'; end if;

  insert into ledger_entry (ledger_transaction_id, ledger_account_id, unit, direction, amount, movement_id, effective_at, balance_after)
  select v_id, a.id, a.unit, e->>'direction', (e->>'amount')::numeric(78,0),
         coalesce(nullif(e->>'movement_id','')::uuid, nullif(p->>'movement_id','')::uuid), now(), 0
    from jsonb_array_elements(p->'entries') e
    join ledger_account a on a.id = (e->>'account_id')::uuid
   order by a.id;
  get diagnostics v_n = row_count;
  if v_n < 2 or v_n <> jsonb_array_length(p->'entries') then
    raise exception 'a transaction needs at least two entries, each on an existing account' using errcode = 'check_violation';
  end if;

  -- 1. balances per unit
  select unit into v_bad from ledger_entry where ledger_transaction_id = v_id group by unit
  having sum(case when direction = 'debit' then amount else -amount end) <> 0 limit 1;
  if found then raise exception 'does not balance for %', v_bad using errcode = 'check_violation'; end if;

  -- 2. stays inside one business
  select a.id::text into v_bad from ledger_entry e join ledger_account a on a.id = e.ledger_account_id
   where e.ledger_transaction_id = v_id and a.app_id is not null and a.app_id is distinct from v_app limit 1;
  if found then raise exception 'touches account % of another business', v_bad using errcode = 'check_violation'; end if;

  -- 3. every line is allowed for this kind
  select a.kind || ' ' || e.direction into v_bad from ledger_entry e join ledger_account a on a.id = e.ledger_account_id
   where e.ledger_transaction_id = v_id
     and v_kind <> 'reversal'
     and not exists (select 1 from ledger_posting_rule r
                      where r.transaction_kind = v_kind and r.account_kind = a.kind and r.direction = e.direction)
   limit 1;
  if found then raise exception '% cannot %', v_kind, v_bad using errcode = 'check_violation'; end if;

  -- 4. what it does to the business's own balances, per unit
  select coalesce(sum(case when e.direction = 'credit' then e.amount else -e.amount end), 0) into v_net
    from ledger_entry e join ledger_account a on a.id = e.ledger_account_id
   where e.ledger_transaction_id = v_id
     and a.kind in ('business_treasury','business_fee_revenue','business_payout_held','business_fee_held','customer_balance','business_receivable','customer_position');
  if (v_rule.owner_net = 'zero' and v_net <> 0) or (v_rule.owner_net = 'negative' and v_net > 0)
     or (v_rule.owner_net = 'positive' and v_net < 0) then
    raise exception '% may not change the business''s balances by %', v_kind, v_net using errcode = 'check_violation';
  end if;

  -- 5. money entering or leaving a business matches the record behind it
  if v_rule.requires = 'onchain_transfer' then
    select o.amount into v_src from onchain_transfer o
     where o.id = nullif(p->>'onchain_transfer_id','')::uuid and o.status = 'confirmed'
       and (v_kind = 'unattributed_receipt' or o.app_id = v_app);
    if v_src is null or (v_kind <> 'unattributed_receipt' and v_src <> v_net) then
      raise exception '% must match a confirmed on-chain transfer of the same business and amount', v_kind using errcode = 'check_violation';
    end if;
  elsif v_rule.requires = 'fiat_transfer' then
    select f.usdc_amount into v_src from fiat_transfer f
     where f.id = nullif(p->>'fiat_transfer_id','')::uuid and f.app_id = v_app
       and ((v_kind = 'fiat_deposit' and f.direction = 'in' and f.status = 'completed')
         or (v_kind = 'fiat_return' and f.direction = 'in' and f.status = 'returned'));
    if v_src is null or v_src <> abs(v_net) then
      raise exception '% must match a fiat transfer of the same business and amount', v_kind using errcode = 'check_violation';
    end if;
  elsif v_rule.requires = 'payout' then
    select y.amount into v_src from payout y where y.id = nullif(p->>'payout_id','')::uuid and y.app_id = v_app;
    if v_src is null then raise exception '% must point at a payout of the same business', v_kind using errcode = 'check_violation'; end if;
    select coalesce(sum(e.amount), 0) into v_net from ledger_entry e join ledger_account a on a.id = e.ledger_account_id
     where e.ledger_transaction_id = v_id and a.kind = 'business_payout_held';
    if v_net <> v_src then raise exception '% must move exactly the payout amount', v_kind using errcode = 'check_violation'; end if;
  elsif v_rule.requires = 'external_ref' and coalesce(p->>'external_ref','') = '' then
    raise exception '% needs the venue''s own event id in external_ref', v_kind using errcode = 'check_violation';
  elsif v_rule.requires = 'reversal' then
    perform 1 from ledger_transaction r where r.id = nullif(p->>'reverses_transaction_id','')::uuid and r.app_id is not distinct from v_app;
    if not found then raise exception 'a reversal must point at a transaction of the same business' using errcode = 'check_violation'; end if;
    if exists (
         (select ledger_account_id, amount, case direction when 'debit' then 'credit' else 'debit' end
            from ledger_entry where ledger_transaction_id = nullif(p->>'reverses_transaction_id','')::uuid
          except all
          select ledger_account_id, amount, direction from ledger_entry where ledger_transaction_id = v_id)
         union all
         (select ledger_account_id, amount, direction from ledger_entry where ledger_transaction_id = v_id
          except all
          select ledger_account_id, amount, case direction when 'debit' then 'credit' else 'debit' end
            from ledger_entry where ledger_transaction_id = nullif(p->>'reverses_transaction_id','')::uuid)) then
      raise exception 'a reversal must mirror the original exactly' using errcode = 'check_violation';
    end if;
  end if;

  -- 6. no balance below its floor
  select b.ledger_account_id::text into v_bad from account_balance b
   where b.ledger_account_id in (select ledger_account_id from ledger_entry where ledger_transaction_id = v_id)
     and b.floor is not null and b.balance < b.floor limit 1;
  if found then raise exception 'would take account % below zero', v_bad using errcode = 'check_violation'; end if;

  return v_id;
end $$;

create function ledger_set_account_status(p_account uuid, p_status text, p_reason text) returns void
language plpgsql security definer set search_path = pg_catalog, public, pg_temp as $$
declare v_old text;
begin
  if not pg_has_role(session_user, 'uf_platform', 'MEMBER') then
    raise exception 'only platform staff can freeze, unfreeze or close accounts' using errcode = 'insufficient_privilege';
  end if;
  if coalesce(p_reason, '') = '' then raise exception 'a reason is required' using errcode = 'check_violation'; end if;
  select status into v_old from ledger_account where id = p_account for update;
  if not found then raise exception 'no such account' using errcode = 'no_data_found'; end if;
  update ledger_account set status = p_status where id = p_account;
  insert into ledger_account_status_change (ledger_account_id, from_status, to_status, reason, changed_by)
  values (p_account, v_old, p_status, p_reason, session_user);
end $$;

-- -----------------------------------------------------------------------------
-- Guards on the rows ledger_post trusts. The runtime role (uf_app) writes payout
-- destinations and the transfer rows that deposits are posted against. Column
-- grants already stop it changing an address or a destination's 24-hour wait;
-- these triggers close what grants cannot express. They apply to every role,
-- the migration role included.
-- -----------------------------------------------------------------------------

-- Refuses to make a payout destination active before its 24-hour wait is over.
create function payout_destination_wait_guard() returns trigger language plpgsql as $$
begin
  if new.status = 'active' and now() < new.active_from then
    raise exception 'payout destination % cannot be active before %', new.id, new.active_from
      using errcode = 'check_violation';
  end if;
  return new;
end $$;

create trigger payout_destination_wait_guard
  before insert or update on payout_destination
  for each row execute function payout_destination_wait_guard();

-- Keeps the business a transfer belongs to and its confirmed status from ever changing once set.
create function onchain_transfer_write_once() returns trigger language plpgsql as $$
begin
  if old.app_id is not null and new.app_id is distinct from old.app_id then
    raise exception 'onchain transfer % already belongs to app %', old.id, old.app_id
      using errcode = 'check_violation';
  end if;
  if old.status = 'confirmed' and new.status <> 'confirmed' then
    raise exception 'onchain transfer % is confirmed and cannot become %', old.id, new.status
      using errcode = 'check_violation';
  end if;
  return new;
end $$;

create trigger onchain_transfer_write_once
  before update on onchain_transfer
  for each row execute function onchain_transfer_write_once();

-- Keeps a fiat transfer's USDC amount, asset and rate from changing once they are written.
create function fiat_transfer_write_once() returns trigger language plpgsql as $$
begin
  if old.usdc_amount is not null and new.usdc_amount is distinct from old.usdc_amount then
    raise exception 'fiat transfer % already has a USDC amount', old.id using errcode = 'check_violation';
  end if;
  if old.asset_id is not null and new.asset_id is distinct from old.asset_id then
    raise exception 'fiat transfer % already has an asset', old.id using errcode = 'check_violation';
  end if;
  if old.rate is not null and new.rate is distinct from old.rate then
    raise exception 'fiat transfer % already has a rate', old.id using errcode = 'check_violation';
  end if;
  return new;
end $$;

create trigger fiat_transfer_write_once
  before update on fiat_transfer
  for each row execute function fiat_transfer_write_once();

-- -----------------------------------------------------------------------------
-- Signature record: append only for every role, and a row for every reserve
-- proposal we build
-- -----------------------------------------------------------------------------
create function signature_record_forbid_change() returns trigger language plpgsql as $$
begin
  raise exception 'the signature record cannot be changed: % on % is not allowed', tg_op, tg_table_name
    using errcode = 'insufficient_privilege', hint = 'Add a new row instead.';
end $$;

create trigger signature_record_no_change   before update or delete on signature_record for each row execute function signature_record_forbid_change();
create trigger signature_record_no_truncate before truncate on signature_record for each statement execute function signature_record_forbid_change();
create trigger signature_checkpoint_guard   before update or delete on signature_checkpoint for each row execute function ledger_checkpoint_guard();
create trigger signature_checkpoint_no_truncate before truncate on signature_checkpoint for each statement execute function signature_record_forbid_change();

-- Records a reserve proposal each time one is built: inserted prepared, or moved to prepared with its transaction.
create function signature_record_proposal() returns trigger
language plpgsql security definer set search_path = pg_catalog, public, pg_temp as $$
declare
  w platform_wallet%rowtype;
  m_app int;
  built bytea;
begin
  if new.status <> 'prepared' then
    return new;
  end if;
  if tg_op = 'UPDATE' and old.status = 'prepared'
     and old.safe_tx_hash is not distinct from new.safe_tx_hash
     and old.vault_message is not distinct from new.vault_message
     and old.squads_index is not distinct from new.squads_index then
    return new;
  end if;
  select * into w from platform_wallet where id = new.platform_wallet_id;
  select app_id into m_app from movement where id = new.movement_id;
  built := coalesce(convert_to(new.safe_tx_hash, 'UTF8'), new.vault_message,
                    convert_to(new.id::text || ':' || coalesce(new.squads_index::text, ''), 'UTF8'));
  insert into signature_record (attempt_id, app_id, chain_id, wallet_address, wallet_kind, purpose, outcome,
                                movement_id, request_hash, summary, caller)
  values (new.id, m_app, new.chain_id, w.address, 'platform', 'reserve_proposal', 'proposed',
          new.movement_id, sha256(built),
          jsonb_build_object('proposal_id', new.id, 'purpose', new.purpose, 'reference_id', new.reference_id,
                             'safe_nonce', new.safe_nonce, 'safe_tx_hash', new.safe_tx_hash, 'squads_index', new.squads_index),
          case when new.prepared_by is null then 'system' else 'staff:' || new.prepared_by::text end);
  return new;
end $$;

create trigger reserve_proposal_signature_record after insert or update on reserve_proposal
  for each row execute function signature_record_proposal();

-- -----------------------------------------------------------------------------
-- Referral rewards
-- -----------------------------------------------------------------------------
-- Refuses a change out of cancelled or paid (except a paid reward whose transfer failed going back to payable),
-- and any change to what the reward is for.
create function referral_reward_guard() returns trigger language plpgsql as $$
begin
  if new.amount <> old.amount or new.recipient_customer_id <> old.recipient_customer_id or new.trigger <> old.trigger
     or new.source_ref <> old.source_ref or new.referral_id <> old.referral_id then
    raise exception 'referral reward % cannot change what it is for', old.id using errcode = 'check_violation';
  end if;
  if old.status = 'cancelled' and new.status <> 'cancelled' then
    raise exception 'referral reward % is cancelled', old.id using errcode = 'check_violation';
  end if;
  if old.status = 'paid' and new.status <> 'paid' and not (new.status = 'payable' and old.movement_id is not null) then
    raise exception 'referral reward % is paid', old.id using errcode = 'check_violation';
  end if;
  return new;
end $$;

create trigger referral_reward_guard before update on referral_reward
  for each row execute function referral_reward_guard();

-- -----------------------------------------------------------------------------
-- Roles and owners. The ledger and signature protections hold only with these.
-- -----------------------------------------------------------------------------
do $$
declare r text;
begin
  foreach r in array array['ledger_owner','uf_app','uf_platform','uf_reconciler'] loop
    if not exists (select 1 from pg_roles where rolname = r) then execute format('create role %I nologin', r); end if;
  end loop;
end $$;

alter table ledger_account owner to ledger_owner;
alter table ledger_transaction owner to ledger_owner;
alter table ledger_entry owner to ledger_owner;
alter table account_balance owner to ledger_owner;
alter table ledger_checkpoint owner to ledger_owner;
alter table accounting_period owner to ledger_owner;
alter table account_balance_snapshot owner to ledger_owner;
alter table ledger_kind_rule owner to ledger_owner;
alter table ledger_posting_rule owner to ledger_owner;
alter table ledger_account_status_change owner to ledger_owner;
alter table signature_record owner to ledger_owner;
alter table signature_checkpoint owner to ledger_owner;
alter function ledger_post(jsonb) owner to ledger_owner;
alter function ledger_set_account_status(uuid, text, text) owner to ledger_owner;
alter function ledger_entry_apply() owner to ledger_owner;
alter function ledger_transaction_stamp() owner to ledger_owner;
alter function signature_record_proposal() owner to ledger_owner;

-- -----------------------------------------------------------------------------
-- Grants on the ledger and the signature record
-- -----------------------------------------------------------------------------
revoke all on ledger_account, ledger_transaction, ledger_entry, account_balance, ledger_checkpoint, accounting_period,
              account_balance_snapshot, ledger_kind_rule, ledger_posting_rule, ledger_account_status_change from public;
grant select on ledger_account, ledger_transaction, ledger_entry, account_balance, accounting_period,
                ledger_kind_rule, ledger_posting_rule, ledger_account_status_change to uf_app, uf_platform, uf_reconciler;
grant insert on ledger_account to uf_app, uf_platform;
grant select, insert on ledger_checkpoint to uf_reconciler;
grant update (anchored_at, anchor_ref) on ledger_checkpoint to uf_reconciler;
grant select, insert on account_balance_snapshot to uf_reconciler;
grant select on account_balance_snapshot to uf_platform;
grant insert, update (status, closed_by, closed_at) on accounting_period to uf_platform;

grant select, insert on signature_record to uf_app;
grant select on signature_record to uf_platform, uf_reconciler;
grant select, insert on signature_checkpoint to uf_reconciler;
grant update (anchored_at, anchor_ref) on signature_checkpoint to uf_reconciler;
grant select on signature_checkpoint to uf_platform;

-- The posting function and the proposal trigger read the records that money must match.
grant select on app, customer, onchain_transfer, fiat_transfer, payout, movement, platform_wallet to ledger_owner;
grant references on app, customer, customer_wallet, venue_account, business_deposit_address, platform_wallet, asset,
                    movement, payout, fiat_transfer, onchain_transfer, platform_user to ledger_owner;

revoke execute on function ledger_post(jsonb), ledger_set_account_status(uuid, text, text) from public;
grant execute on function ledger_post(jsonb) to uf_app, uf_platform;
grant execute on function ledger_set_account_status(uuid, text, text) to uf_platform;

-- Runtime roles cannot create their own tables, functions or triggers anywhere.
revoke create on schema public from public;
do $$ begin execute format('revoke temporary on database %I from public', current_database()); end $$;

-- -----------------------------------------------------------------------------
-- Grants on the wallet tables. The app reads and inserts, and may update only
-- status and bookkeeping columns. No runtime role can change an address, a
-- payout destination's details or its 24-hour wait once written.
-- -----------------------------------------------------------------------------
grant select on chain, asset, platform_wallet, platform_wallet_signer, reserve_spending_limit, till_float_rule,
                business_deposit_address, payout_destination, fiat_transfer, payout, movement, movement_leg,
                chain_cursor, onchain_transfer, reconciliation_run, reconciliation_result
  to uf_app, uf_platform, uf_reconciler;
grant insert on business_deposit_address, fiat_transfer, payout, movement, movement_leg, onchain_transfer to uf_app;
grant insert (app_id, kind, label, chain_id, address, provider, provider_account_ref, requested_by) on payout_destination to uf_app;
grant update (status, removed_at, updated_at) on payout_destination to uf_app;
grant update (status, retired_at) on business_deposit_address to uf_app;
grant update (status, usdc_amount, asset_id, rate, failure_code, completed_at, updated_at) on fiat_transfer to uf_app;
grant update (status, fiat_transfer_id, failure_code, completed_at, closed_at, updated_at) on payout to uf_app;
grant update (status, onchain_transfer_id, failure_code, completed_at, updated_at) on movement to uf_app;
grant update (status, nonce, tx_hash, cctp_message_hash, attestation_status, fee_asset_id, fee_amount, error, broadcast_at, confirmed_at, updated_at,
              solana_event_account, solana_event_reclaim_tx, solana_event_reclaimed_at, prepare_failures)
  on movement_leg to uf_app;
grant update (block_hash, block_number, attribution, status, confirmed_at, movement_leg_id, updated_at, app_id) on onchain_transfer to uf_app;
grant update (attribution, updated_at) on onchain_transfer to uf_platform;
grant select, insert, update on wallet_nonce, chain_cursor to uf_app;
grant select, insert, update on wallet_nonce to uf_platform;
grant insert, update on platform_wallet_signer, reserve_spending_limit, till_float_rule, chain, asset to uf_platform;
grant insert on platform_wallet to uf_platform;
grant update (label, status, paused_reason, activated_at, retired_at, updated_at) on platform_wallet to uf_platform;
grant insert, update on reconciliation_run, reconciliation_result to uf_reconciler;
grant select, insert on customer_wallet, venue_account to uf_app;
grant select on customer_wallet, venue_account to uf_reconciler;
grant update (status, archived_at) on customer_wallet to uf_app;
grant update (agent_address, agent_key_ref, agent_key_expires_at, agent_key_revoked_at, activated_at, updated_at) on venue_account to uf_app;

grant select, insert on platform_provider_call to uf_app, uf_platform;
grant update (status, provider_ref, attempts, last_error, updated_at) on platform_provider_call to uf_app, uf_platform;
grant select on platform_provider_call to uf_reconciler;

grant select on reserve_proposal, reserve_proposal_signature to uf_app, uf_platform, uf_reconciler;
grant insert on reserve_proposal to uf_app, uf_platform;
grant update (status, safe_nonce, safe_tx_hash, squads_index, vault_message, execution_tx_hash, failure_reason, updated_at)
  on reserve_proposal to uf_app;
grant update (status, safe_nonce, safe_tx_hash, squads_index, vault_message, execution_tx_hash, prepared_by, updated_at, failure_reason)
  on reserve_proposal to uf_platform;
grant insert on reserve_proposal_signature to uf_app, uf_platform;

grant select on gas_charge_pending to uf_app, uf_platform, uf_reconciler;
grant insert on gas_charge_pending to uf_app;
grant update (charged_at) on gas_charge_pending to uf_app;

grant select on venue_settlement_cursor to uf_app, uf_platform, uf_reconciler;
grant insert on venue_settlement_cursor to uf_app;
grant update (synced_to_ms, updated_at, stalled_ref, stalled_error, stalled_at) on venue_settlement_cursor to uf_app;

grant select, insert, update, delete on work_backoff to uf_app, uf_platform;

grant select on app_trading_limit to uf_app, uf_platform, uf_reconciler;
grant insert on app_trading_limit to uf_app;
grant update (price_band_bps, sign_rps, sign_burst, updated_by, updated_at, max_order_usdc, max_daily_turnover_usdc) on app_trading_limit to uf_app;

grant select, insert on builder_approval to uf_app;
grant update (builder_address, max_fee_tenth_bps, status, nonce, attempts, last_error, approved_at, updated_at) on builder_approval to uf_app;
grant select on builder_approval to uf_platform, uf_reconciler;

grant select, insert on referral_reward to uf_app;
grant update (status, pay_attempt, movement_id, ledger_transaction_id, paid_at, paid_ref, released_at,
  cancelled_at, cancel_reason, cancelled_by, updated_at) on referral_reward to uf_app;
grant select on referral_reward to uf_platform, uf_reconciler;

grant select, insert on builder_sweep to uf_app;
grant select on builder_sweep to uf_platform, uf_reconciler;

grant select, insert on solana_sign_request to uf_app;
grant select on solana_sign_request to uf_platform, uf_reconciler;

grant select, insert on solana_position, solana_trade to uf_app;
grant update (quantity, cost, updated_at) on solana_position to uf_app;
grant select on solana_position, solana_trade to uf_platform, uf_reconciler;

grant select on reconciliation_skip to uf_app, uf_platform, uf_reconciler;
grant insert on reconciliation_skip to uf_reconciler;

-- -----------------------------------------------------------------------------
-- Grants on the vendoring tables the wallet service reads or shares. Reads only
-- on app, customer, console_user and platform_user; the shared plumbing tables
-- (queue, retry keys, rate limits, provider intents, webhook dedupe, audit) get
-- the writes their helpers need. API keys and agents are read to sign
-- businesses in; only a key's last-used time and address may be written. The
-- trade signer reads the market, limit, fee and referral tables.
-- -----------------------------------------------------------------------------
grant select on app, customer, console_user, platform_user to uf_app, uf_platform, uf_reconciler;
grant select, insert, update on outbox, provider_call, audit_chain_head to uf_app, uf_platform;
grant select, insert on inbound_event, audit_event, audit_event_detail to uf_app, uf_platform;
grant select, insert, update, delete on idempotency_record to uf_app, uf_platform;
grant select, insert, update, delete on limit_counter, idempotency_key to uf_app, uf_platform;
grant select on api_key, agent to uf_app, uf_platform;
grant update (last_used_at, last_used_ip) on api_key to uf_app;
grant select on market, app_market, app_capability, app_product, tier_limit to uf_app;
grant select on app_trading_fee, referral_settings, referral_code, referral to uf_app, uf_platform, uf_reconciler;
