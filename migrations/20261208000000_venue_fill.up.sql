-- Hyperliquid and Phoenix fills as settlement read them: what each traded, so trading activity can show volume.
-- Written once per fill by the settlement worker, in the same transaction as the fill's ledger posts. Never updated.

create table venue_fill (
  app_id           int not null,
  external_ref     text not null check (length(external_ref) between 1 and 300),
  venue_account_id uuid not null,
  customer_id      uuid not null,
  venue            text not null check (venue in ('hyperliquid', 'phoenix')),
  symbol           text not null check (length(symbol) between 1 and 100),
  size             numeric not null check (size >= 0),
  price            numeric not null check (price >= 0),
  notional         numeric(78,0) not null check (notional >= 0),
  filled_at        timestamptz not null,
  created_at       timestamptz not null default now(),
  primary key (app_id, external_ref),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id),
  foreign key (app_id, customer_id) references customer (app_id, id)
);
create index venue_fill_app_filled_at on venue_fill (app_id, filled_at);
comment on table venue_fill is
  'One settled Hyperliquid or Phoenix fill: the market, the size in base units of the coin, the price and the notional in USDC base units. external_ref is the fill''s ledger reference. Written once, never updated.';

grant select, insert on venue_fill to uf_app;
grant select on venue_fill to uf_platform, uf_reconciler;
