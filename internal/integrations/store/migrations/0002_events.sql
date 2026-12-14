-- Inbound events, one row per delivery. The processor drains pending and failed rows.
-- Tables only: the integrations schema and its grants come from the Postgres image.
create table integrations.events (
  id              bigint generated always as identity primary key,
  integration     text not null,
  event_id        text not null,
  topic           text not null,
  tenant          text not null default '',
  headers         jsonb not null default '{}'::jsonb,   -- only id, topic, tenant and keepHeaders
  body            jsonb not null,
  received_at     timestamptz not null default now(),
  state           text not null default 'pending'
                  check (state in ('pending', 'processing', 'done', 'failed', 'dead')),
  attempts        int not null default 0,
  next_attempt_at timestamptz not null default now(),
  locked_until    timestamptz,
  last_error      text,
  processed_at    timestamptz,                          -- set when the row reaches done or dead
  constraint events_integration_event_id_key unique (integration, event_id),
  constraint events_event_id_length check (char_length(event_id) between 1 and 200)
);
create index events_due_idx on integrations.events (next_attempt_at) where state in ('pending', 'failed');
create index events_tenant_idx on integrations.events (integration, tenant, received_at desc);
create index events_retention_idx on integrations.events (processed_at) where state in ('done', 'dead');
revoke all on integrations.events from public, anon, authenticated;
grant select on integrations.events to service_role;
