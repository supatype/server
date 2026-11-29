# Default consent page bundle

This directory is embedded into the auth server (`consent_page.go`) and served at
`GET /oauth/consent`, which is `/auth/v1/oauth/consent` on a project's API URL.

The files here are a placeholder. The real bundle is a static build of `<McpConsent />` from
`packages/react` in the supatype repository, wrapped in a thin entry point. When it lands, replace
`index.html` and add the built assets beside it; they are served under `/oauth/consent/<file>`.

Rules the bundle has to follow, because the page is served with a strict Content Security Policy:

- No inline script and no inline style. Scripts and styles load from files in this directory.
- It talks only to its own origin (the auth API), so `connect-src` is `'self'`.
- Client logos may load over https.
- This README is never served.
