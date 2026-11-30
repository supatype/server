# Default consent page bundle

This directory is embedded into the auth server (`consent_page.go`) and served at
`GET /oauth/consent`, which is `/auth/v1/oauth/consent` on a project's API URL.

`index.html` and `assets/` are a static build of `<McpConsent />` from `packages/react` in the
supatype repository, wrapped by `packages/mcp-consent-page`. Replace them after a change to the page
with:

    pnpm --filter @supatype/mcp-consent-page build
    pnpm --filter @supatype/mcp-consent-page bundle <this directory>

The files are served under `/oauth/consent/<file>`. Rules the bundle has to follow, because the page
is served with a strict Content Security Policy:

- No inline script and no inline style. Scripts and styles load from files in this directory.
- It talks only to its own origin, so `connect-src` is `'self'`. It calls the auth API under
  `/auth/v1` (settings, authorize, token, otp, the consent routes) and one document beside itself,
  `/auth/v1/oauth/consent/config`, which the gateway answers (`internal/gateway/consent_config.go`)
  with the app's name from the manifest. Nothing about the project is built into the bundle, and no
  key is involved.
- Client logos may load over https.
- This README is never served.
