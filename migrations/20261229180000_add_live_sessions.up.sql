-- Which of these sessions are still live.
--
-- Realtime checks a token when a socket opens. Sign-out, a revoked session and a deleted user
-- remove the row in sessions, and this is how realtime learns of it: it asks about the session ids
-- its open sockets hold, and gets back those that still exist and are not past not_after.
--
-- It runs with its owner's rights, so its caller needs no access to sessions. Row security is off
-- inside it, so a setup where a policy would hide rows gets an error instead of an empty answer.
-- Only realtime's login may run it. That login exists on Cloud only: self-host's realtime logs in
-- as the database owner. The server grants it again after every migrate, for a login made later.

/* auth_migration: 20261229180000 */
create or replace function {{ index .Options "Namespace" }}.live_sessions(ids uuid[])
returns setof uuid
language sql
stable
security definer
set search_path = pg_catalog, pg_temp
set row_security = off
as $$
  select s.id
    from {{ index .Options "Namespace" }}.sessions s
   where s.id = any($1)
     and (s.not_after is null or s.not_after > pg_catalog.now())
$$;

-- Default privileges hand EXECUTE to PUBLIC and, on the Supatype image and Cloud, to other roles.
-- Every one of those grants is taken back.
/* auth_migration: 20261229180000 */
do $$
declare
  routine regprocedure := '{{ index .Options "Namespace" }}.live_sessions(uuid[])'::regprocedure;
  holder record;
begin
  for holder in
    select distinct acl.grantee, r.rolname
      from pg_catalog.pg_proc p
     cross join lateral pg_catalog.aclexplode(coalesce(p.proacl, pg_catalog.acldefault('f', p.proowner))) acl
      left join pg_catalog.pg_roles r on r.oid = acl.grantee
     where p.oid = routine and acl.grantee <> p.proowner
  loop
    execute pg_catalog.format('revoke all on function %s from %s', routine,
      case when holder.grantee = 0 then 'public' else pg_catalog.quote_ident(holder.rolname) end);
  end loop;

  if exists (select 1 from pg_catalog.pg_roles where rolname = 'supatype_realtime_admin') then
    -- Only a role that may pass USAGE on can grant it. Where the schema belongs to another role,
    -- as on the Supatype image, whoever makes the login has to grant it.
    if pg_catalog.has_schema_privilege('{{ index .Options "Namespace" }}', 'usage with grant option') then
      grant usage on schema {{ index .Options "Namespace" }} to supatype_realtime_admin;
    end if;
    execute pg_catalog.format('grant execute on function %s to supatype_realtime_admin', routine);
  end if;
end $$;

/* auth_migration: 20261229180000 */
comment on function {{ index .Options "Namespace" }}.live_sessions(uuid[]) is
  'Auth: the ids among these whose session exists and is not past not_after. For realtime only.';
