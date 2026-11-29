-- Per-user API keys for the app MCP (/mcp/v1).
--
-- A key is made by the signed-in end user, shown once, and stored only as a SHA-256 hash. It is
-- valid on the app MCP alone: the MCP's gateway exchanges it for a short app-resource token that
-- acts as the user, with the scopes recorded here. Revoking a key stops new exchanges.

/* auth_migration: 20261129120000 */
create table if not exists {{ index .Options "Namespace" }}.mcp_api_keys (
    id uuid not null default gen_random_uuid(),
    user_id uuid not null references {{ index .Options "Namespace" }}.users(id) on delete cascade,
    name text not null,
    key_hash bytea not null,
    scopes text[] not null,
    created_at timestamptz not null default now(),
    last_used_at timestamptz null,
    revoked_at timestamptz null,

    constraint mcp_api_keys_pkey primary key (id),
    constraint mcp_api_keys_key_hash_key unique (key_hash),
    constraint mcp_api_keys_name_length check (char_length(name) >= 1 and char_length(name) <= 100),
    constraint mcp_api_keys_scopes_known check (scopes <@ array['mcp:read', 'mcp:write']::text[] and cardinality(scopes) >= 1)
);

/* auth_migration: 20261129120000 */
create index if not exists mcp_api_keys_user_id_idx
    on {{ index .Options "Namespace" }}.mcp_api_keys (user_id);
