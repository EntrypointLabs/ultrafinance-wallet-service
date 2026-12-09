-- Fills from every venue settlement reads, with the side, the venue's order id and the fee, so other services can
-- read one account's fills. Jupiter and World swaps and Jupiter prediction market fills are recorded too. Each
-- Jupiter prediction market history event settlement books is written once in prediction_event, which is what makes
-- booking it again a no-op.

alter table venue_fill drop constraint venue_fill_venue_check;
alter table venue_fill add constraint venue_fill_venue_check check (venue in ('hyperliquid', 'phoenix', 'jupiter', 'world', 'jupiter_pm'));
alter table venue_fill add column side text check (side in ('buy', 'sell'));
alter table venue_fill add column order_id text check (length(order_id) between 1 and 200);
alter table venue_fill add column fee numeric;
comment on column venue_fill.side is 'Whether the fill bought or sold; null on fills settled before it was recorded.';
comment on column venue_fill.order_id is 'The venue''s order id (a Solana transaction signature for Jupiter and World swaps); null when the venue gives none.';
comment on column venue_fill.fee is 'The fee paid on the fill in decimal USDC; for Jupiter and World swaps, our fee. Null when unknown.';
create index venue_fill_account_filled_at on venue_fill (venue_account_id, filled_at);

create table prediction_event (
  app_id           int not null,
  venue_account_id uuid not null,
  event_id         text not null check (length(event_id) between 1 and 100),
  customer_id      uuid not null,
  event_type       text not null check (length(event_type) between 1 and 50),
  position         text not null check (length(position) between 32 and 44),
  usdc_change      numeric(78,0) not null,
  cost_change      numeric(78,0) not null,
  pnl              numeric(78,0) not null,
  occurred_at      timestamptz not null,
  created_at       timestamptz not null default now(),
  primary key (app_id, venue_account_id, event_id),
  foreign key (app_id, venue_account_id) references venue_account (app_id, id),
  foreign key (app_id, customer_id) references customer (app_id, id)
);
comment on table prediction_event is
  'One Jupiter prediction market history event settlement booked: the USDC it moved for the customer, the cost it moved into (positive) or out of the position, and the pnl it realised, in USDC base units. position is the position account the cost is held under in solana_position. Written once, never updated.';

grant select, insert on prediction_event to uf_app;
grant select on prediction_event to uf_platform, uf_reconciler;
