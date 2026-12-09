-- What the console's open interest and liquidation figures read. Liquidations are written once per fill by the
-- settlement worker, in the same transaction as the fill. Open interest is a snapshot of the customers' open perp
-- positions per business, venue and UTC day, written by the open interest worker; each run overwrites the day's
-- figures with the latest reading, so a day holds what was open when it was last read.

create table venue_liquidation (
  app_id           int not null,
  external_ref     text not null check (length(external_ref) between 1 and 300),
  venue_account_id uuid not null,
  customer_id      uuid not null,
  venue            text not null check (venue in ('hyperliquid', 'phoenix')),
  symbol           text not null check (length(symbol) between 1 and 100),
  side             text not null check (side in ('long', 'short')),
  size             numeric not null check (size >= 0),
  price            numeric not null check (price >= 0),
  notional         numeric(78,0) not null check (notional >= 0),
  liquidated_at    timestamptz not null,
  created_at       timestamptz not null default now(),
  primary key (app_id, external_ref),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id),
  foreign key (app_id, customer_id) references customer (app_id, id)
);
create index venue_liquidation_app_liquidated_at on venue_liquidation (app_id, liquidated_at);
comment on table venue_liquidation is
  'One fill a venue made to close a customer''s position by force: the market, the side of the position it closed, the size in base units of the coin, the price and the notional in USDC base units. external_ref is the fill''s ledger reference. Written once, never updated.';

create table open_interest_day (
  app_id         int not null references app (app_id),
  venue          text not null check (venue in ('hyperliquid', 'phoenix')),
  day            date not null,
  long_notional  numeric(78,0) not null check (long_notional >= 0),
  short_notional numeric(78,0) not null check (short_notional >= 0),
  positions      int not null check (positions >= 0),
  taken_at       timestamptz not null,
  primary key (app_id, venue, day)
);
comment on table open_interest_day is
  'The business''s customers'' open perp positions on one venue as last read on one UTC day: long and short notional in USDC base units and how many positions. A day with no row was not read.';

create table open_interest_market (
  app_id         int not null references app (app_id),
  venue          text not null check (venue in ('hyperliquid', 'phoenix')),
  symbol         text not null check (length(symbol) between 1 and 100),
  day            date not null,
  long_notional  numeric(78,0) not null check (long_notional >= 0),
  short_notional numeric(78,0) not null check (short_notional >= 0),
  positions      int not null check (positions >= 0),
  taken_at       timestamptz not null,
  primary key (app_id, venue, symbol, day),
  foreign key (app_id, venue, day) references open_interest_day (app_id, venue, day)
);
comment on table open_interest_market is
  'open_interest_day split per market. A market whose positions closed later that day keeps its row with zeros.';

grant select, insert on venue_liquidation to uf_app;
grant select on venue_liquidation to uf_platform, uf_reconciler;
grant select, insert, update on open_interest_day, open_interest_market to uf_app;
grant select on open_interest_day, open_interest_market to uf_platform, uf_reconciler;
