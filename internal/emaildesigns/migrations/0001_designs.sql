-- A project's own email designs: the published one and every saved version. The schema is created by
-- the engine at the first push that declares emails, never here. Only the server's own login reads
-- these tables.
create table email.designs (
  name         text primary key,
  live         jsonb,
  live_version integer,
  published_at timestamptz,
  published_by text,
  updated_at   timestamptz not null default now(),
  check ((live is null) = (live_version is null)),
  check ((live is null) = (published_at is null))
);
revoke all on email.designs from public, anon, authenticated, service_role;

create table email.design_versions (
  name          text not null references email.designs (name) on delete cascade,
  version       integer not null check (version >= 1),
  design        jsonb not null,
  created_at    timestamptz not null default now(),
  created_by    text,
  restored_from integer,
  primary key (name, version)
);
revoke all on email.design_versions from public, anon, authenticated, service_role;
