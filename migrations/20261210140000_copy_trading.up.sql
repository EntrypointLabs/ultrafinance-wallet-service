-- Copy trading. Fills now record, where the venue gives it, the position before them, so a
-- follower's order can mirror a trader opening, adding to, reducing or closing a position. Copy fees get their own
-- ledger account and two kinds: an accrual moves a fee from the copier's balance into the business's copy fees
-- payable, and a settlement pays it out to the trader's balance and the business's fee revenue.

alter table venue_fill add column start_position numeric;
comment on column venue_fill.start_position is
  'The account''s signed position in the market just before this fill, as the venue reported it (Hyperliquid startPosition). Null when the venue does not report it.';
create index venue_fill_app_created_at on venue_fill (app_id, created_at, external_ref);

alter table ledger_account drop constraint ledger_account_kind_check;
alter table ledger_account add constraint ledger_account_kind_check check (kind in (
  'business_treasury','business_fee_revenue','business_payout_held','business_fee_held','customer_balance',
  'platform_revenue','unattributed','wallet_holding','venue_holding','in_transit','platform_expense','platform_equity',
  'business_receivable','reconciliation_difference','customer_position','position_holding',
  'copy_fee_payable'));                                         -- copy fees taken from copiers and not yet paid out
alter table ledger_account drop constraint ledger_account_business_kinds_have_app;
alter table ledger_account add constraint ledger_account_business_kinds_have_app check (
  kind not in ('business_treasury','business_fee_revenue','business_payout_held','business_fee_held','customer_balance',
    'venue_holding','business_receivable','customer_position','position_holding','copy_fee_payable') or app_id is not null);

alter table ledger_transaction drop constraint ledger_transaction_kind_check;
alter table ledger_transaction add constraint ledger_transaction_kind_check check (kind in (
  'business_deposit','fiat_deposit','deposit_sweep','allocate','deallocate','fund_customer','venue_transfer',
  'customer_return','trade_settlement','venue_fee','business_fee','gas_charge','gas_spend','activation_fee',
  'reserve_refill','till_rebalance','till_return','gas_top_up','transit_send','transit_receive','payout_hold',
  'payout_release','payout_complete','unattributed_receipt','unattributed_claim','unattributed_return',
  'reserve_withdrawal','circle_fee','fee_charge','fiat_return','equity_contribution','reconciliation_adjustment',
  'reversal','fee_hold','fee_release','referral_reward','builder_sweep','position_cost',
  'copy_fee_accrual',                                           -- a copy fee taken from a copier's balance
  'copy_fee_settlement'));                                      -- accrued copy fees paid to the trader and the business

-- The posting rules accept writes from ledger_owner only.
set role ledger_owner;

insert into ledger_kind_rule (transaction_kind, owner_net, requires, staff_only, business_only) values
  ('copy_fee_accrual','zero','external_ref',false,true),
  ('copy_fee_settlement','zero','external_ref',false,true);

insert into ledger_posting_rule (transaction_kind, account_kind, direction) values
  ('copy_fee_accrual','customer_balance','debit'), ('copy_fee_accrual','copy_fee_payable','credit'),
  ('copy_fee_settlement','copy_fee_payable','debit'), ('copy_fee_settlement','customer_balance','credit'),
  ('copy_fee_settlement','business_fee_revenue','credit');

reset role;

-- The same posting function, counting copy fees payable among the business's own balances.
create or replace function ledger_post(p jsonb) returns uuid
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
     and a.kind in ('business_treasury','business_fee_revenue','business_payout_held','business_fee_held','customer_balance','business_receivable','customer_position','copy_fee_payable');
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
