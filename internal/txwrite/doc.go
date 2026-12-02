// Package txwrite is the app MCP's transaction path: the one place the gateway opens a database
// transaction as the calling end user, for SQL tools (Read) and, in later sessions, bulk writes.
//
// The path logs in as `authenticator`, the login PostgREST uses, and switches to `authenticated`
// inside each transaction with SET LOCAL ROLE semantics (set_config('role', ..., true)). It sets what
// PostgREST sets, in PostgREST's order, so row rules, field masks and audit triggers see the same
// session as on the REST path. Nothing is set at session level, so a pooled connection carries no
// identity between calls.
//
// It fails closed: a pool whose login is a superuser, can bypass row rules, or cannot switch to
// `authenticated` is refused when a connection is opened (see CheckLogin), and a managed server that
// serves many projects from one process has no per-project pool, so it refuses (503
// tx_path_unavailable) rather than write to whichever database the process happened to open.
package txwrite
