-- The custom domain's issuer an authorization was asked for at.
--
-- The redirect back to the client names the issuer (RFC 9207), and the consent that produces it can
-- arrive on another host, so the issuer has to live on the authorization.
--
-- Nullable: none means the project's own configured issuer.

/* auth_migration: 20261229120000 */
alter table if exists {{ index .Options "Namespace" }}.oauth_authorizations
  add column if not exists issuer text null;
