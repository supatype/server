-- Every email a record change asked for: what is queued, what was sent, and why one was not. A row
-- holds the recipient and the record's values, which are personal data, so finished rows are deleted
-- after the retention and erasing a record deletes its rows.
create table email.deliveries (
  id              uuid primary key,
  seq             bigint generated always as identity unique,
  event_id        text not null unique,
  email           text not null,
  model           text not null,
  table_name      text not null,
  event           text not null,
  record          jsonb not null,
  details         jsonb not null,
  recipient       text,
  status          text not null default 'pending'
    check (status in ('pending', 'sending', 'retrying', 'waiting', 'sent', 'failed', 'held', 'recorded')),
  -- A person asked for this one, so the limits no longer apply to it.
  approved        boolean not null default false,
  design_version  integer,
  subject         text,
  html            text,
  plain           text,
  attempts        integer not null default 0,
  cycle           integer not null default 1,
  cycle_attempts  integer not null default 0,
  occurred_at     timestamptz not null,
  created_at      timestamptz not null default now(),
  next_attempt_at timestamptz,
  last_attempt_at timestamptz,
  sent_at         timestamptz,
  finished_at     timestamptz,
  provider_id     text,
  reason          text
);
create index deliveries_due on email.deliveries (seq)
  where status in ('pending', 'sending', 'retrying', 'waiting');
-- While a project is at its hourly limit, many emails can wait and the rest are read past them.
create index deliveries_active on email.deliveries (seq)
  where status in ('pending', 'sending', 'retrying');
create index deliveries_waiting on email.deliveries (seq) where status = 'waiting';
create index deliveries_by_email on email.deliveries (email, seq desc);
create index deliveries_sent on email.deliveries (sent_at) where sent_at is not null;
create index deliveries_sent_to on email.deliveries (email, lower(recipient), sent_at) where sent_at is not null;
create index deliveries_finished on email.deliveries (finished_at)
  where status in ('sent', 'failed', 'held', 'recorded');
create index deliveries_by_table on email.deliveries (table_name);
revoke all on email.deliveries from public, anon, authenticated, service_role;

create table email.delivery_attempts (
  id          bigint generated always as identity primary key,
  delivery_id uuid not null references email.deliveries (id) on delete cascade,
  attempt     integer not null,
  outcome     text not null check (outcome in ('sent', 'retry', 'failed')),
  started_at  timestamptz not null,
  finished_at timestamptz not null,
  reason      text
);
create index delivery_attempts_by_delivery on email.delivery_attempts (delivery_id, id);
revoke all on email.delivery_attempts from public, anon, authenticated, service_role;
