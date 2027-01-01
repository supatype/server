-- Connections whose key a person pasted into Studio, and the run that keeps their rows in step.
-- event_secret_sealed holds the secret that signs the service's events, sealed like the key
-- (HKDF id = id || ':event-secret'). details is what may be shown about the connection and
-- setup_state is what the setup hook needs to undo its work: neither ever holds a secret.
-- The schema is created by the Postgres image, never here.
alter table integrations.connections drop constraint connections_key_kind_check;
alter table integrations.connections add constraint connections_key_kind_check
  check (key_kind in ('token-exchange', 'oauth-code', 'static', 'pasted'));
alter table integrations.connections
  add column event_secret_sealed text,
  add column details jsonb not null default '{}',
  add column setup_state jsonb not null default '{}',
  add column connected_by text,
  add column connected_at timestamptz;

-- catch_up is the run a hook does page by page. source_table is empty for it: it covers the whole
-- integration. completed_at is when a run last read everything.
alter table integrations.sync_state drop constraint sync_state_phase_check;
alter table integrations.sync_state add constraint sync_state_phase_check
  check (phase in ('first_copy', 'changes', 'sweep', 'catch_up'));
alter table integrations.sync_state add column completed_at timestamptz;
