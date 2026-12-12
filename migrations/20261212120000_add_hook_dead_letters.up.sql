-- Dead letters for after hooks.
--
-- An after hook is delivered at least once from the change log. When a delivery has used up its
-- retries, the listener saves it here instead of dropping it, and moves on, so one broken hook no
-- longer holds a batch back and a missed call is not lost. An operator can list these, replay them
-- (the hook is called again with the same delivery id, so a handler that guards on the id does not
-- apply a change twice) or discard them.
--
-- The payload is exactly what the hook was sent: rows with restricted columns already removed, so
-- nothing is kept here that the change log did not already hold. A payload over 1 MiB is not kept
-- (payload is null and payload_dropped is true); such a delivery can be discarded but not replayed.
-- row_keys holds the primary key of up to 20 of the rows the delivery was for.
--
-- A delivery that is dead-lettered again, say after a crash re-read it, adds to the same row.

/* auth_migration: 20261212120000 */
create table if not exists {{ index .Options "Namespace" }}.hook_dead_letters (
	id bigint generated always as identity,
	delivery_id text not null,
	function_name text not null,
	event text not null,
	schema_name text not null,
	table_name text not null,
	operation text not null,
	row_keys jsonb not null default '[]'::jsonb,
	timeout_ms integer not null default 0,
	on_unavailable text not null default '',
	depth integer not null default 1,
	payload jsonb null,
	payload_bytes integer not null default 0,
	payload_dropped boolean not null default false,
	attempts integer not null,
	last_error text not null default '',
	first_failed_at timestamptz not null default now(),
	last_failed_at timestamptz not null default now(),

	constraint hook_dead_letters_pkey primary key (id),
	constraint hook_dead_letters_delivery_key unique (delivery_id, function_name),
	constraint hook_dead_letters_error_length check (char_length(last_error) <= 2000),
	constraint hook_dead_letters_payload_kept check (payload is not null or payload_dropped)
);

/* auth_migration: 20261212120000 */
create index if not exists hook_dead_letters_function_idx
	on {{ index .Options "Namespace" }}.hook_dead_letters (function_name, id);

/* auth_migration: 20261212120000 */
alter table {{ index .Options "Namespace" }}.hook_dead_letters enable row level security;

/* auth_migration: 20261212120000 */
revoke all on table {{ index .Options "Namespace" }}.hook_dead_letters from public;

/* auth_migration: 20261212120000 */
comment on table {{ index .Options "Namespace" }}.hook_dead_letters is
  'Auth: after-hook deliveries whose retries ran out, kept so an operator can replay or discard them.';
