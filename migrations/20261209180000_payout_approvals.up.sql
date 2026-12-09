-- Payout approvals: a business may require its own people to approve a payout of a set size before it is sent.
-- The policy is one row per business; no row means approvals are off. A payout made while the policy applies keeps
-- how many approvals it needs, and each person's decision is written once.

create table payout_approval_policy (
  app_id             int primary key references app (app_id),
  threshold_usd      numeric not null check (threshold_usd >= 0),
  approvals_required smallint not null check (approvals_required between 0 and 3),
  admins_may_approve boolean not null,
  updated_by         uuid not null references console_user (id),
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now()
);
comment on table payout_approval_policy is
  'A business''s rule for approving its payouts: a payout of threshold_usd or more needs approvals_required of its people to approve it before it is sent. approvals_required 0, or no row, means approvals are off. admins_may_approve says whether admins may approve as well as owners.';

alter table payout add column approvals_required smallint not null default 0 check (approvals_required between 0 and 3);
alter table payout add column approved_at timestamptz;
comment on column payout.approvals_required is
  'How many of the business''s people must approve this payout before it is sent, fixed when it was made. 0 means none.';
comment on column payout.approved_at is 'When the last approval the payout needed came in.';

create table payout_decision (
  app_id          int not null,
  payout_id       uuid not null,
  console_user_id uuid not null references console_user (id),
  decision        text not null check (decision in ('approved','rejected')),
  reason          text check (length(reason) <= 500),
  created_at      timestamptz not null default now(),
  primary key (app_id, payout_id, console_user_id),
  foreign key (app_id, payout_id) references payout (app_id, id)
);
comment on table payout_decision is
  'One person''s approval or rejection of a payout that waits for approval. Written once per person and payout, never updated.';

grant select on payout_approval_policy, payout_decision to uf_app, uf_platform, uf_reconciler;
grant insert, update on payout_approval_policy to uf_app;
grant insert on payout_decision to uf_app;
grant update (approved_at) on payout to uf_app;
