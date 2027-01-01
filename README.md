# supatype-server

Unified API gateway for the [Supatype](https://github.com/supatype/supatype) platform: local dev, self-host, and production.

**Product:** [github.com/supatype](https://github.com/supatype) · **Docs:** [supatype.github.io/supatype](https://supatype.github.io/supatype/)

Most users run this via the CLI (`supatype dev` or `supatype self-host compose up`); you only need this repo if you are hacking on the server itself.

Repository: [github.com/supatype/server](https://github.com/supatype/server)

## Overview

`supatype-server` is the unified Supatype runtime process. It includes the Auth API and also serves as the API edge/gateway for other Supatype services.

It can:

- Run Auth (`/auth/v1`) with migrations and background workers.
- Proxy PostgREST (`/rest/v1`) and GraphQL (`/graphql/v1`).
- Serve Storage by proxy, or via a deprecated built-in local filesystem mode that needs an opt-in (`/storage/v1`).
- Proxy Edge Functions to a functions worker or in-process Deno (`/functions/v1`).
- Expose Functions admin endpoints (`/admin/v1/functions`). With no functions directory set, the list is
  empty and the env routes answer 409.
- Serve Realtime WebSockets when enabled (`/realtime/v1`).
- Expose admin and Studio support endpoints (`/admin/v1`, `/studio-config`, `/sql`).
- Serve application content from `/` (none/static/proxy modes).

## Route Map

- `/auth/v1/*` -> Auth API
- `/rest/v1/*` -> PostgREST
- `/graphql/v1/*` -> GraphQL
- `/storage/v1/*` -> local storage handler or storage proxy
- `/functions/v1/*` -> Deno functions proxy, including a project function named `admin`
- `/realtime/v1/*` -> realtime WebSocket handler
- `/admin/v1/functions/*` -> functions admin API (service-role key required)
- `/admin/v1/emails/*` -> email designs (service-role key required). `503` with a reason until the manifest declares `emails` and the `email` schema exists
  - `GET /admin/v1/emails/designs`, `GET .../designs/{name}` -> every declared or stored email, and one with its draft and published design
  - `PUT .../designs/{name}/draft` -> save a version; body `{"baseVersion": n, "design": {...}}`, `409` when a newer one exists
  - `POST .../designs/{name}/publish` -> body `{"version": n}`, or none for the newest. Only a published design is ever sent
  - `GET .../designs/{name}/versions`, `GET .../versions/{n}`, `POST .../versions/{n}/restore` -> history (newest 50 and the published one are kept); restoring makes a new draft
  - `GET /admin/v1/emails/deliveries` -> the emails record changes asked for, newest first (`email`, `status`, `limit`, `before`); `GET .../deliveries/{id}` adds what was written in it and every attempt
  - `GET .../deliveries/hour` -> what the project sent in the last hour, its limit, how many emails are being retried, how many wait for room, and when there is some
  - `POST .../deliveries/{id}/send` -> send it again, or send one that was held or waits; `409` while it is being sent
  - Emails go out only with `SUPATYPE_MAILER_RECORD_EMAILS=true`, and never in dev mode. Otherwise each is kept as `recorded` with the reason
  - `SUPATYPE_EMAILS_PER_HOUR` (100): what is over it is `waiting` and goes out by itself, oldest first, as the hour frees up
  - One address gets one email 5 times a day, or the email's own `perAddressPerDay`. What is over it is `held` until a person sends it. A fixed address from a variable has no such limit unless the email sets one
  - `SUPATYPE_EMAIL_DELIVERY_RETENTION_DAYS` (30) is how long finished emails are kept
- `/admin/v1/*` -> admin API
  - `GET /admin/v1/site/status` -> what the app mount serves (mode, dir or upstream, SPA fallback, file count, bytes); read-only
  - `GET /admin/v1/hooks/dead-letters` -> after-hook deliveries whose retries ran out (`function`, `table`, `after`, `limit`); oldest first, without payloads
  - `POST /admin/v1/hooks/dead-letters/replay` -> call the hook again with the same delivery id; body `{"ids":[..]}` or `{"function":"name"}`, at most 100 per call
  - `POST /admin/v1/hooks/dead-letters/discard` -> drop dead letters; same body
  - An after hook is called once for each table and operation in a transaction, or several times in order when there are more rows than its `rowsPerCall` (100 by default, 1,000 at most) or more than 1 MiB of them. Each such call is its own dead letter when it fails. A save too large for memory is held in a temporary file while it is sent, in the directory `TMPDIR` names. Leave room there for twice the largest save: while it is full the save cannot be read, and every hook waits until there is room
  - A save of more than 10 calls is stored in `auth.hook_saves` and `auth.hook_save_parts`, compressed, and sent from there, so the changes after it do not wait and a restart carries on from the next part. Two hooks are sent stored saves at a time, and hooks that are not answering have two places of their own. Later saves of the same table for the same function are stored behind it and go out up to 8 at a time once it is sent, unless the hook sets `waitForLargeSaves` to `false`. At most 128 MiB is stored, or an eighth of `max_slot_wal_keep_size` where that is less: past that a large save is sent as it is read and later changes wait. The same happens when the tables cannot be used, after waiting up to a minute for them. `/health` reports `queued_saves`, `queued_calls` and `oldest_queued_at`
  - An older server does not know these tables. Before going back to one, wait until `/health` reports no `queued_saves`, or those saves wait until the newer server is back. A database restored from a backup to an earlier moment may send a stored save again, with the same delivery ids
- `/studio-config` -> Studio config payload
- `/sql` -> SQL runner endpoint
- `/supatype-env.json`, `/supatype-env.js` -> the public API address, anon key and the site's public values (see `SUPATYPE_PUBLIC_ENV`)
- `/*` -> app runtime (`none`, `static`, or `proxy`)

The functions admin API's old address, `/functions/v1/admin/*`, still answers for a transition: a
request there that carries the service-role key and names one of the API's own routes (`/list`,
`/env`, `/{name}/logs`, ...) goes to the admin API, and every other request there is a call to the
project's function named `admin`. Move callers to `/admin/v1/functions`.

## Runtime Modes

Set `SUPATYPE_MODE` to control gateway behavior:

- `dev` (default): permissive CORS and optional dev-proxy behavior.
- `standalone`: automatic ACME/TLS support for direct hosting.
- `managed`: tenant HMAC verification middleware (hosted multi-tenant gateway).

## Quick Start

> **Using Supatype as a product?** Run `npx supatype@latest init` then `supatype dev` (see the [docs](https://supatype.github.io/supatype/#local-dev)). The steps below are for **server contributors** cloning this repo.

### Prerequisites

- Go 1.26.12+
- Docker (for local Postgres with the provided compose file)

### 1) Configure environment

Create `.env` from `example.env` and set required values (especially DB and JWT values).

### 2) Start local Postgres

```bash
docker-compose -f docker-compose-dev.yml up -d postgres
```

### 3) Build

```bash
make build
```

Or with plain Go:

```bash
go build -o supatype-server .
```

### 4) Run

```bash
./supatype-server
```

Health check:

- [http://localhost:9999/health](http://localhost:9999/health)

## CLI Commands

Default `supatype-server` behavior runs migrations and then starts serving.

Available commands:

- `supatype-server serve`
- `supatype-server migrate`
- `supatype-server version`
- `supatype-server admin createuser <email> <password> [role]`
- `supatype-server admin deleteuser <email-or-uuid>`

## Configuration

`supatype-server` reads:

- Auth/API config from `.env` and `SUPATYPE_*` environment variables.
- Server/gateway config from `SUPATYPE_*` variables.
- Optional route manifest (default `.supatype/manifest.json`).

Service switches. The route manifest switches upstream services on and off with one shape,
`"services": { "<name>": { "enabled": true | false } }`, for `realtime`, `storage` and `functions`. It is
read per request, so a switch takes effect without a restart. A service the manifest says nothing about
keeps the server's start value: storage is on unless `SUPATYPE_STORAGE_DISABLED`, functions are on when
`SUPATYPE_FUNCTIONS_WORKER_URL` is set, and realtime is off. A service switched off is answered by the
gateway itself (realtime and functions 404, storage 503 `storage_unavailable`), and `/health` reports it
as `{"enabled": false, "skipped": true, "status": "disabled"}`, not counted toward readiness. The legacy
`realtime_enabled` and `functions_enabled` keys are still read as the same switches; a `services` entry
wins over its legacy key.

Common `SUPATYPE_*` variables:

- `SUPATYPE_MODE`
- `SUPATYPE_APP_MODE`
- `SUPATYPE_APP_STATIC_DIR`
- `SUPATYPE_APP_UPSTREAM`
- `SUPATYPE_MANIFEST_PATH`
- `SUPATYPE_POSTGREST_URL`
- `SUPATYPE_GRAPHQL_URL` (unset: PostgREST's URL, where pg_graphql is an RPC)
- `SUPATYPE_GRAPHQL_DISABLED` (answer `/graphql/v1` with 501 `graphql_unavailable`; native `supatype dev` sets it. `SUPATYPE_GRAPHQL_DISABLED_REASON=project` says the project switched it off (`services.graphql: false`), which `supatype self-host` renders so the 501 reads "switched off for this project" as on Cloud. `/health` and `/health/ready` then report `components.graphql.status` as `disabled`, do not probe it, and do not count it toward readiness)
- `SUPATYPE_STORAGE_URL`
- `SUPATYPE_STORAGE_DISABLED` (answer every `/storage/v1` request with 503 `storage_unavailable`, whatever `STORAGE_PROVIDER` or the storage URLs say; native `supatype dev` sets it when its storage service could not start. `/health` and `/health/ready` then report `components.storage.status` as `disabled`, do not probe it, and do not count it toward readiness. It is only the starting value: the route manifest's `services.storage.enabled` overrides it while the server runs, see Service switches below)
- `SUPATYPE_FUNCTIONS_WORKER_URL`
- `SUPATYPE_WORKER_SECRET` (the project's secret for that worker. The server never sends it: it signs its own calls (model hooks, the log tail, the function list) with it, in `X-Supatype-Worker-Signature`, and strips any copy of that header a caller sends on `/functions/v1`. A signature is good once, for 60 seconds, for one method, path and query; it does not cover the body. The worker refuses those routes unsigned, so both must hold the same value. The in-process Deno worker is given it too)
- `SUPATYPE_FUNCTIONS_LOG_TO_STDOUT` (default off. When `true`, the in-process Deno worker's output is also written to this server's own stdout, one line per worker line, prefixed `[function-name]` or `[deno]` for a line that names no function. The lines are always kept for Studio; this only adds the copy. Native `supatype dev` sets it)
- `SUPATYPE_DENO_PATH`
- `SUPATYPE_DENO_FUNCTIONS_DIR`
- `SUPATYPE_DENO_PORT`
- `SUPATYPE_TENANT_HMAC_SECRET` (the platform-wide secret the tenant signature used to be made with directly. Transition fallback only: while it is set, a signature made with it is accepted for any tenant. Removing it turns the fallback off. See Tenant signing keys below)
- `SUPATYPE_TENANT_SIGNING_KEY` (a tenant gateway's own key, `tenantKey(master, tenantId)`. Needs `SUPATYPE_MANAGED_PROJECT_REF`, and verifies only requests signed for that ref)
- `SUPATYPE_TENANT_MASTER_SECRET` (the platform server's master, which derives each tenant's key per request from the tenant ID the request claims. Never set it on a tenant gateway)
- `SUPATYPE_TLS_DOMAIN`
- `SUPATYPE_PUBLIC_ENV` (default `true`). `GET /supatype-env.json` answers `{"url":...,"anonKey":...}` for `supatype build`, and `GET /supatype-env.js` sets `window.__SUPATYPE_ENV__` for a static app's script tag, whatever `SUPATYPE_APP_MODE` is and ahead of a file of the same name in the app. `url` is `SUPATYPE_URL`, else `SUPATYPE_API_EXTERNAL_URL` without a trailing `/auth/v1`; on a custom domain listed in `SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES` (as `https://<domain>/mcp/v1`) it is that domain. The key is `SUPATYPE_ANON_KEY`. The service role key is never served. A misconfigured deployment names every setting to fix, one per line, key before URL: no anon key, an anon key whose JWT role is `service_role` (refused, never echoed), or neither URL set. `/supatype-env.json` answers that text as a 503 with `no-store`. `/supatype-env.js` answers 200 with `no-store` and `window.__SUPATYPE_ENV__ = {"error":"..."};` carrying the same text and no key, because a browser neither runs a script answered with an error status nor tells the page why, and the client throws that reason on its first call. The static site's own public values, which `supatype push` writes into the manifest as `public_env` (self-host) or the control plane publishes in the tenant config (Cloud), are served in the same two documents as an `env` member, `{"url":...,"anonKey":...,"env":{"NAME":"value"}}`, read from the live manifest on every request so a change reaches the next page load. Every visitor can read them. `env` is left out when there are none. Set `false` for an API-only project: both paths then answer 404.

Tenant signing keys (managed mode):

Kong signs `X-Supatype-Tenant` as `X-Supatype-Tenant-Sig`, the lowercase hex of `HMAC-SHA256(key = signingKey, msg = tenantId)`.
`signingKey` is per tenant: `tenantKey(master, tenantId)` is the lowercase hex of
`HMAC-SHA256(key = master, msg = "supatype-tenant-signing-v1|" + tenantId)`, used as the key text as written. A tenant
gateway holds only its own key (`SUPATYPE_TENANT_SIGNING_KEY`) and refuses any tenant other than its
`SUPATYPE_MANAGED_PROJECT_REF`, so a key leaked from one project namespace signs for no other tenant. The platform
server (empty managed ref) holds `SUPATYPE_TENANT_MASTER_SECRET` and derives the key from the claimed tenant ID.
Test vector: master `test-master`, tenant `abc` gives key `8c1a2dea9dc060d76b030ce410a8f28a0bab31af0e15635e8d097d257d8794ee`
and signature `ba6930d6e6facfc1f29c1587659566f0316baf365aef0ffe37ddb0a43eb9b088`.

Moving off the old shared secret takes stepped releases, none of which drops a request:

1. Release this server everywhere with `SUPATYPE_TENANT_HMAC_SECRET` still set. Nothing changes: the old signature is accepted.
2. Set `SUPATYPE_TENANT_MASTER_SECRET` on the platform server and `SUPATYPE_TENANT_SIGNING_KEY` (with the ref) on each tenant gateway.
3. Move Kong to sign with each tenant's derived key. Both signatures are accepted meanwhile.
4. Once Kong and every namespace are on per-tenant keys, remove `SUPATYPE_TENANT_HMAC_SECRET` from every deployment. The fallback is off, and a request signed with the shared secret is refused.

SAML single sign-on (the service provider side of `/auth/v1/sso`):

- `SUPATYPE_SAML_ENABLED`, `SUPATYPE_SAML_PRIVATE_KEY` (standard base64, PKCS#1, RSA 2048 or more,
  exponent 65537), `SUPATYPE_SAML_ALLOW_ENCRYPTED_ASSERTIONS`,
  `SUPATYPE_SAML_RELAY_STATE_VALIDITY_PERIOD`, `SUPATYPE_SAML_EXTERNAL_URL`,
  `SUPATYPE_SAML_RATE_LIMIT_ASSERTION`.
- The SP certificate in the metadata (`/auth/v1/sso/saml/metadata`) is derived from the private key
  alone. Changing the host or the encrypted-assertions setting does not change it, so identity
  providers keep trusting it; only a new key does.
- Key rotation: set `SUPATYPE_SAML_NEXT_PRIVATE_KEY` (same format) to the new key. While it is set,
  the metadata lists both certificates, AuthnRequests are still signed with the current key, and an
  assertion encrypted to either key is accepted, by the HTTP-POST and artifact bindings alike. Once
  every identity provider has the new certificate, move the new key to `SUPATYPE_SAML_PRIVATE_KEY`
  and clear `SUPATYPE_SAML_NEXT_PRIVATE_KEY`.
- An identity provider registered by `metadata_url` must use HTTPS, except when `SUPATYPE_MODE=dev`,
  where `http` is accepted too, for a local test identity provider.

Local storage mode (deprecated):

The built-in local filesystem store is deprecated and is not mounted by default. Use the storage
service file backend instead (set `STORAGE_BACKEND=file` and `STORAGE_FILE_PATH`), or SeaweedFS. To
keep using the built-in store, set `STORAGE_ALLOW_LOCAL=1`.

## Migrations

Migrations are run automatically when starting `supatype-server` directly.

Run manually:

```bash
./supatype-server migrate
```

## Development

```bash
make build
make test
make vet
make static
make format
```

Dev container helpers:

```bash
make dev
make down
```

## License

See `LICENSE`.
