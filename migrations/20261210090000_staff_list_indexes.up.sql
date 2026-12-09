-- Indexes for the staff lists under /admin/v1: unattributed transfers, payouts and reconciliation runs, each newest
-- first with optional filters. Additive only.

create index onchain_transfer_staff_idx on onchain_transfer (id)
  where attribution in ('unattributed', 'claimed', 'returned');
create index payout_newest_idx on payout (id);
create index payout_status_idx on payout (status, id);
create index reconciliation_run_status_idx on reconciliation_run (status, id);
