-- Durable history for timed jobs and declarative webhooks. The schema is created by the Postgres
-- image, never here. Only the server's own login reads these tables.
create table integrations.job_runs (
  id          bigint generated always as identity primary key,
  job_name    text not null,
  trigger_kind text not null check (trigger_kind in ('timer', 'manual')),
  status      text not null check (status in ('running', 'ok', 'rejected', 'unavailable', 'error', 'skipped')),
  started_at  timestamptz not null,
  finished_at timestamptz,
  duration_ms bigint not null default 0,
  http_status integer,
  error       text
);
create index job_runs_job_idx on integrations.job_runs (job_name, id desc);
create index job_runs_started_idx on integrations.job_runs (started_at);
revoke all on integrations.job_runs from public, anon, authenticated, service_role;

create table integrations.webhook_deliveries (
  id              uuid primary key,
  seq             bigint generated always as identity unique,
  event_id        text not null unique,
  webhook_name    text not null,
  model           text not null default '',
  table_name      text not null default '',
  event           text not null check (event in ('create', 'update', 'delete')),
  status          text not null default 'pending'
                  check (status in ('pending', 'sending', 'retrying', 'delivered', 'failed')),
  payload         jsonb not null,
  attempts        integer not null default 0,
  cycle_attempts  integer not null default 0,
  occurred_at     timestamptz not null,
  created_at      timestamptz not null default now(),
  next_attempt_at timestamptz,
  last_attempt_at timestamptz,
  finished_at     timestamptz,
  response_status integer,
  last_error      text
);
create index webhook_deliveries_due_idx on integrations.webhook_deliveries (next_attempt_at)
  where status in ('pending', 'retrying');
create index webhook_deliveries_webhook_seq_idx on integrations.webhook_deliveries (webhook_name, seq desc);
create index webhook_deliveries_retention_idx on integrations.webhook_deliveries (created_at)
  where status in ('delivered', 'failed');
revoke all on integrations.webhook_deliveries from public, anon, authenticated, service_role;

create table integrations.webhook_delivery_attempts (
  id              bigint generated always as identity primary key,
  delivery_id     uuid not null references integrations.webhook_deliveries (id) on delete cascade,
  attempt_number  integer not null,
  status          text not null check (status in ('delivered', 'retry', 'failed')),
  started_at      timestamptz not null,
  finished_at     timestamptz not null,
  duration_ms     bigint not null default 0,
  response_status integer,
  error           text
);
create index webhook_delivery_attempts_delivery_idx
  on integrations.webhook_delivery_attempts (delivery_id, id);
revoke all on integrations.webhook_delivery_attempts from public, anon, authenticated, service_role;
