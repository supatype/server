-- Content-triggered static site rebuilds: one row per request to the build target. The schema is
-- created by the Postgres image, never here. Only the server's own login reads these tables.
create table integrations.site_rebuilds (
  id                 uuid primary key default gen_random_uuid(),
  status             text not null default 'pending'
                     check (status in ('pending', 'sending', 'sent', 'deployed', 'failed', 'no_deploy', 'superseded')),
  reason             text not null check (reason in ('changes', 'scheduled', 'manual')),
  sites              jsonb not null default '"all"'::jsonb,
  changes            jsonb not null default '{}'::jsonb,   -- { "Post": { "insert": 3, "update": 1, "delete": 0 } }
  scheduled_hits     int not null default 0,              -- visibleAt moments folded into this row
  manual             boolean not null default false,      -- fire without waiting for quiet
  first_change_at    timestamptz not null default now(),
  last_change_at     timestamptz not null default now(),
  held_until         timestamptz,                         -- set while over the hourly limit
  attempts           int not null default 0,
  next_attempt_at    timestamptz,
  sent_at            timestamptz,
  target_status      int,                                 -- HTTP status of the last answer
  last_error         text,
  deployment_version text,
  deployed_at        timestamptz,
  requested_by       text,                                -- Studio user id or 'cli' for manual rows
  created_at         timestamptz not null default now()
);
create unique index site_rebuilds_one_pending on integrations.site_rebuilds ((true)) where status = 'pending';
create unique index site_rebuilds_one_sending on integrations.site_rebuilds ((true)) where status = 'sending';
create index site_rebuilds_created_idx on integrations.site_rebuilds (created_at desc);
create index site_rebuilds_sent_idx on integrations.site_rebuilds (sent_at) where sent_at is not null;
revoke all on integrations.site_rebuilds from public, anon, authenticated, service_role;

-- One row: the fold position and the trigger's own state.
create table integrations.site_rebuild_state (
  id                   boolean primary key default true check (id),
  folded_through_lsn   pg_lsn,          -- last commit LSN folded into a row
  consecutive_failures int not null default 0,
  paused_at            timestamptz,
  next_visible_at      timestamptz,     -- the next future visibleAt across watched tables
  updated_at           timestamptz not null default now()
);
revoke all on integrations.site_rebuild_state from public, anon, authenticated, service_role;
