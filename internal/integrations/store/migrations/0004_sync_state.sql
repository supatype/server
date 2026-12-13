-- Where each tenant's copy of an outside service stands, one row per (integration, tenant, model
-- table, phase). The first copy keeps its page cursor here, so a restart resumes where it stopped.
-- attempts counts consecutive transient failures, for the retry backoff. Only the server's own
-- login reads these tables. The schema is created by the Postgres image, never here.
create table integrations.sync_state (
  integration  text not null,
  tenant       text not null default '',
  source_table text not null,
  phase        text not null check (phase in ('first_copy', 'changes', 'sweep')),
  status       text not null default 'due' check (status in ('due', 'running', 'idle', 'failed')),
  cursor       text,
  run_id       uuid,
  due_at       timestamptz not null default now(),
  attempts     int not null default 0,
  last_error   text,
  updated_at   timestamptz not null default now(),
  primary key (integration, tenant, source_table, phase)
);
create index sync_state_due_idx on integrations.sync_state (due_at) where status = 'due';
create unlogged table integrations.sweep_seen (
  run_id      uuid not null,
  external_id text not null,
  primary key (run_id, external_id)
);
revoke all on integrations.sync_state, integrations.sweep_seen from public, anon, authenticated, service_role;
