-- The RFC 8707 resource an OAuth session was authorised for.
--
-- An access token issued from an authorization code that carried a `resource` lists that resource in
-- its aud claim. A refresh builds a new access token from the session alone, so the resource has to
-- live on the session or the audience would be lost on the first refresh.
--
-- Nullable: sessions that did not come from an OAuth grant with a resource have none, and keep the
-- single user audience.

/* auth_migration: 20261127120000 */
alter table if exists {{ index .Options "Namespace" }}.sessions
  add column if not exists resource text null;

/* auth_migration: 20261127120000 */
alter table {{ index .Options "Namespace" }}.sessions
  add constraint sessions_resource_length check (char_length(resource) <= 2048);
