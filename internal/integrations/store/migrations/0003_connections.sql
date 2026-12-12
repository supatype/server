-- Held connection keys, one row per (integration, tenant). The sealed columns hold the output of
-- crypto.EncryptedString when database encryption is on and the plain key when it is off; the
-- server's own login is the only reader. The schema is created by the Postgres image, never here.
create table integrations.connections (
  id                 uuid primary key default gen_random_uuid(),
  integration        text not null,
  tenant             text not null default '',          -- '' for a platform with no tenant
  state              text not null default 'active' check (state in ('active', 'needs_reauth', 'removed')),
  key_kind           text not null check (key_kind in ('token-exchange', 'oauth-code', 'static')),
  scopes             text[] not null default '{}',
  key_sealed         text,          -- crypto.EncryptedString JSON, HKDF id = id || ':key'
  key_expires_at     timestamptz,
  renewal_sealed     text,          -- HKDF id = id || ':renewal'
  renewal_expires_at timestamptz,
  key_id             text,          -- encryption key id, for rotation scans
  key_swap           jsonb,         -- one-off key swap: {state, attempted_at}; stored before sending
  budget             jsonb,         -- last pacing reading, written lazily
  last_renewed_at    timestamptz,
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  constraint connections_integration_tenant_key unique (integration, tenant)
);
create index connections_renew_idx on integrations.connections (key_expires_at) where state = 'active';
create index connections_keepalive_idx on integrations.connections (last_renewed_at) where state = 'active';
revoke all on integrations.connections from public, anon, authenticated, service_role;
