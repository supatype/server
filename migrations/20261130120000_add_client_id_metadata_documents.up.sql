-- OAuth clients identified by a Client ID Metadata Document URL
-- (draft-ietf-oauth-client-id-metadata-document).
--
-- A client whose client_id is an https URL gets one row in oauth_clients, keyed by a UUID derived
-- from the URL. Grants, consents, authorizations and sessions all reference oauth_clients(id), so
-- giving the URL client a row keeps those foreign keys, revocation and the user grant list working
-- as they do for a registered client. metadata_url is the URL, the value clients send as client_id.
--
-- The row is rewritten from the fetched document each time the document is fetched again. Deleting
-- the row (the admin client API) blocks the URL: the row is soft deleted and is not brought back.

/* auth_migration: 20261130120000 */
alter type {{ index .Options "Namespace" }}.oauth_registration_type add value if not exists 'metadata_document';

/* auth_migration: 20261130120000 */
alter table {{ index .Options "Namespace" }}.oauth_clients
    add column if not exists metadata_url text null;

/* auth_migration: 20261130120000 */
alter table {{ index .Options "Namespace" }}.oauth_clients
    add constraint oauth_clients_metadata_url_length check (char_length(metadata_url) <= 2048);

/* auth_migration: 20261130120000 */
create unique index if not exists oauth_clients_metadata_url_key
    on {{ index .Options "Namespace" }}.oauth_clients (metadata_url)
    where metadata_url is not null;
