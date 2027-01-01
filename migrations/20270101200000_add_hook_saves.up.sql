-- The queue of large saves waiting to be sent to after hooks.
--
-- A save that takes many calls is stored here instead of being sent while the change log is read, so
-- the hooks, webhooks, emails and rebuilds of later changes do not wait for it, and a restart carries
-- on from the next part. Later saves of the same table for the same function are stored behind it, so
-- they arrive in the order they were made, unless the hook asked for them not to wait.
--
-- A part is what the hook will be sent, compressed: rows with restricted columns already removed, so
-- nothing is kept here that the change log did not already hold. It is cut into chunks because every
-- row written is also read by the other readers of the change log, such as realtime, which hold many
-- rows at once. A part is deleted once its call has answered or is a dead letter. The save's own row
-- stays for a day after that, so a change log read again after a crash does not send the save again.
--
-- kind tells apart the saves one transaction made of one table: its inserts, its updates and so on, in
-- the order it made them.
--
-- cluster is the system identifier of the server the save was made on. A copy of the database made by
-- dump and restore has another, and leaves the original's saves alone.

/* auth_migration: 20270101200000 */
create table if not exists {{ index .Options "Namespace" }}.hook_saves (
	id bigint generated always as identity,
	cluster bigint not null,
	save_key text not null,
	commit_lsn pg_lsn not null,
	kind integer not null default 0,
	schema_name text not null,
	table_name text not null,
	operation text not null,
	event text not null,
	function_name text not null,
	timeout_ms integer not null default 0,
	on_unavailable text not null default '',
	depth integer not null default 1,
	parts integer not null,
	next_part integer not null default 0,
	missed integer not null default 0,
	stored_bytes bigint not null default 0,
	created_at timestamptz not null default now(),
	finished_at timestamptz null,

	constraint hook_saves_pkey primary key (id),
	constraint hook_saves_key unique (cluster, save_key, function_name)
);

/* auth_migration: 20270101200000 */
create index if not exists hook_saves_waiting_idx
	on {{ index .Options "Namespace" }}.hook_saves (schema_name, table_name, function_name, id)
	where finished_at is null;

/* auth_migration: 20270101200000 */
create table if not exists {{ index .Options "Namespace" }}.hook_save_parts (
	save_id bigint not null,
	part integer not null,
	chunk integer not null,
	data bytea not null,

	constraint hook_save_parts_pkey primary key (save_id, part, chunk),
	constraint hook_save_parts_save_fkey foreign key (save_id)
		references {{ index .Options "Namespace" }}.hook_saves (id) on delete cascade
);

/* auth_migration: 20270101200000 */
alter table {{ index .Options "Namespace" }}.hook_save_parts alter column data set storage external;

/* auth_migration: 20270101200000 */
alter table {{ index .Options "Namespace" }}.hook_saves enable row level security;

/* auth_migration: 20270101200000 */
alter table {{ index .Options "Namespace" }}.hook_save_parts enable row level security;

/* auth_migration: 20270101200000 */
revoke all on table {{ index .Options "Namespace" }}.hook_saves from public;

/* auth_migration: 20270101200000 */
revoke all on table {{ index .Options "Namespace" }}.hook_save_parts from public;

/* auth_migration: 20270101200000 */
comment on table {{ index .Options "Namespace" }}.hook_saves is
  'Auth: large saves being sent to after hooks a part at a time. Written and cleared by the server.';

/* auth_migration: 20270101200000 */
comment on table {{ index .Options "Namespace" }}.hook_save_parts is
  'Auth: the compressed calls a large save still owes an after hook. Written and cleared by the server.';
