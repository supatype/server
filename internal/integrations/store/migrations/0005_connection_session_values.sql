-- The values a connection's session lookup found (the app_metadata name without its prefix, to the
-- value), kept on the connection so rows can be stamped with them and a key can be found by one.
-- The GIN index serves the lookup of the active connections that hold a value. The schema is
-- created by the Postgres image, never here.
alter table integrations.connections add column session_values jsonb not null default '{}';
create index connections_session_values_idx on integrations.connections using gin (session_values);
