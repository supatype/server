package txwrite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Identity is who the transaction runs as. The gateway builds it from the verified app caller and the
// claims it minted for this call.
type Identity struct {
	// Claims is what MintAppMCPUserToken signed (the same map, not re-read from the token).
	// Claims["role"] must be AppRole.
	Claims   jwt.MapClaims
	ClientID string
	// Direct says the caller is a signed-in user of a REST-shaped route (POST /nested/v1), not an agent
	// of the app MCP. A direct write carries no x-supatype-via in request.headers, as a REST write
	// carries none (the gateway strips what a caller sends), so a policy or hook cannot mistake a person's
	// write for an agent's.
	Direct    bool
	RequestID string
	Depth     int
	// Schema is the profile schema PostgREST would use for this request (Deps.RestSchema). Default public.
	Schema string
	// Request is the synthetic REST-shaped request hooks are called with: the minted bearer, the MCP
	// headers and the caller's tenant. modelhooks reads the tenant, the surface and previous() from it. Nil
	// is a bare request, which suits a hook map that does not depend on one.
	Request *http.Request
	// AfterPath is the signed x-supatype-after-path mark, set when the request path fires the after
	// hook of this write itself, so the change-log listener skips it.
	AfterPath string
}

// BeginOptions says what the transaction is for.
type BeginOptions struct {
	ReadOnly bool
	Method   string // request.method: GET for a SQL tool, POST or PATCH for a write
	Path     string // request.path as PostgREST sees it: /rpc/<fn> or /<table>
}

// Tx is one open transaction on one pooled connection. Close must always be called.
type Tx struct {
	tx     pgx.Tx
	conn   *pgxpool.Conn
	done   bool
	broken bool
	// closed is set by the first Close, so a second one (a deferred Close after an explicit one) does
	// nothing: the connection has been released and is not the Tx's to touch.
	closed bool
	// release gives back the caller's one-connection slot (userSlots) once the connection is returned.
	release func()
}

// Pgx is the underlying transaction, for the statements of the caller's own plan.
func (t *Tx) Pgx() pgx.Tx { return t.tx }

// Commit ends the transaction. It is sent with context.WithoutCancel and a 2s bound: a cancel that
// arrives before COMMIT rolls back, and once COMMIT is sent the call completes.
func (t *Tx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	err := t.tx.Commit(cctx)
	t.done = true
	if err != nil {
		t.broken = true
	}
	return err
}

// SetMethod changes request.method for the statements that follow (POST before an insert, PATCH
// before an update).
func (t *Tx) SetMethod(ctx context.Context, method string) error {
	_, err := t.tx.Exec(ctx, "SELECT pg_catalog.set_config('request.method', $1, true)", method)
	return err
}

// SetWrite changes request.method and request.path together for the statements that follow, as
// PostgREST would have them for a POST or PATCH to the table.
func (t *Tx) SetWrite(ctx context.Context, method, path string) error {
	_, err := t.tx.Exec(ctx, "SELECT pg_catalog.set_config('request.method', $1, true), pg_catalog.set_config('request.path', $2, true)", method, path)
	return err
}

// SetLocal puts transaction-local settings in place, in one statement. It does nothing for none.
func (t *Tx) SetLocal(ctx context.Context, settings []Setting) error {
	if len(settings) == 0 {
		return nil
	}
	list := make([]setting, len(settings))
	for i, s := range settings {
		list[i] = setting{s.Name, s.Value}
	}
	_, err := t.tx.Exec(ctx, settingsSQL(len(list)), settingsArgs(list)...)
	return err
}

// Close rolls back what is still open and returns the connection. A connection whose transaction did
// not end cleanly is destroyed, not returned.
func (t *Tx) Close() {
	if t.closed {
		return
	}
	t.closed = true
	if !t.done {
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := t.tx.Rollback(rctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.broken = true
		}
		cancel()
		t.done = true
	}
	if t.broken {
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = t.conn.Conn().Close(cctx)
		cancel()
	}
	t.conn.Release()
	if t.release != nil {
		t.release()
	}
}

// acquire takes a connection within AcquireTimeout. A call that waits longer answers busy, and a
// connection the login check refused answers unavailable.
func (e *Executor) acquire(ctx context.Context) (*pgxpool.Conn, error) {
	actx, cancel := context.WithTimeout(ctx, e.cfg.AcquireTimeout)
	defer cancel()
	conn, err := e.cfg.Pool.Acquire(actx)
	if err == nil {
		return conn, nil
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, errBusy()
	}
	return nil, err
}

// Begin opens a transaction and sets, all transaction-local, what PostgREST sets before it runs a
// request (design 1.2), then calls the pre-request function when the project has it. The caller owns
// the Tx and must Close it.
func (e *Executor) Begin(ctx context.Context, id Identity, opts BeginOptions) (*Tx, error) {
	if err := e.Available(); err != nil {
		return nil, err
	}
	if role, _ := id.Claims["role"].(string); role != AppRole {
		return nil, &Error{Status: 403, Code: CodeForbidden, Message: "the call does not run as " + AppRole}
	}
	release, err := e.takeSlot(ctx, id)
	if err != nil {
		return nil, err
	}
	conn, err := e.acquire(ctx)
	if err != nil {
		release()
		return nil, err
	}
	t, err := e.begin(ctx, conn, id, opts)
	if err != nil {
		conn.Release()
		release()
		return nil, err
	}
	t.release = release
	return t, nil
}

// accessMode is the access mode a transaction names when it begins: READ ONLY for a read, and none
// for a write. A write must not name READ WRITE, because that overrides the login's
// default_transaction_read_only, which is how Supatype Cloud makes a project read-only: the write
// would go through. With none named, the login's default decides.
func accessMode(opts BeginOptions) pgx.TxAccessMode {
	if opts.ReadOnly {
		return pgx.ReadOnly
	}
	return ""
}

func (e *Executor) begin(ctx context.Context, conn *pgxpool.Conn, id Identity, opts BeginOptions) (*Tx, error) {
	info, err := infoFor(ctx, conn.Conn())
	if err != nil {
		return nil, destroyOnError(conn, err)
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: accessMode(opts)})
	if err != nil {
		return nil, err
	}
	t := &Tx{tx: tx, conn: conn}
	if _, err := tx.Exec(ctx, resetSessionSQL, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Close()
		return nil, err
	}
	settings, err := e.settings(id, opts, info)
	if err != nil {
		t.Close()
		return nil, err
	}
	if _, err := tx.Exec(ctx, settingsSQL(len(settings)), settingsArgs(settings)...); err != nil {
		t.Close()
		return nil, err
	}
	if info.hookActor {
		if _, err := tx.Exec(ctx, "SELECT auth.emit_hook_actor()"); err != nil {
			t.Close()
			return nil, err
		}
	}
	return t, nil
}

// destroyOnError closes a connection whose login the check refused, so it is never reused.
func destroyOnError(conn *pgxpool.Conn, err error) error {
	var login *LoginError
	if errors.As(err, &login) {
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = conn.Conn().Close(cctx)
		cancel()
	}
	conn.Release()
	return err
}

// resetSessionSQL is the first statement of every transaction (review L2). Project code that runs under
// the caller (a trigger, a policy function, a SQL tool's helper) can `SET` or `set_config(..., false)` a
// session-level value, and it would stay on the pooled connection for the next caller's transaction, where
// a policy reading it with current_setting() would trust it. RESET ALL puts every setting back to what the
// login started with, so no caller starts from another's. It is chosen over DISCARD ALL, which also drops
// the prepared statements pgx caches on the connection, and over a reset when the connection is released,
// because it holds however the last holder ended and is valid on a pooler in transaction mode, where there
// is no stable connection to release into. `role` and `session_authorization` are exempt from RESET ALL
// and are not needed: role is set locally just after, and a login that is not a superuser cannot change
// its session authorization.
const resetSessionSQL = "RESET ALL"

type setting struct{ name, value string }

// settings is the ordered list the transaction starts with: PostgREST's order, then ours so that our
// timeouts win over any the role setting carried.
func (e *Executor) settings(id Identity, opts BeginOptions, info *connInfo) ([]setting, error) {
	claims, err := json.Marshal(id.Claims)
	if err != nil {
		return nil, fmt.Errorf("txwrite: claims: %w", err)
	}
	headers, _ := json.Marshal(requestHeaders(id)) // a map of strings always encodes
	schema := id.Schema
	if schema == "" {
		schema = "public"
	}
	out := []setting{
		{"search_path", strings.Join(append([]string{schema}, e.cfg.ExtraSearchPath...), ", ")},
		{"role", AppRole},
	}
	for _, rs := range info.roleSettings {
		out = append(out, setting{rs[0], rs[1]})
	}
	out = append(out,
		setting{"request.jwt.claims", string(claims)},
		setting{"request.method", opts.Method},
		setting{"request.path", opts.Path},
		setting{"request.headers", string(headers)},
		setting{"request.cookies", "{}"},
		setting{"statement_timeout", millis(e.cfg.Budget.Statement)},
		setting{"lock_timeout", millis(e.cfg.Budget.Lock)},
		setting{"idle_in_transaction_session_timeout", millis(idleInTransaction)},
	)
	return out, nil
}

func millis(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) + "ms" }

// requestHeaders is the documented set, names lower-cased, as PostgREST would carry them.
func requestHeaders(id Identity) map[string]string {
	h := map[string]string{}
	if !id.Direct {
		h["x-supatype-via"] = "mcp"
	}
	if id.ClientID != "" {
		h["x-supatype-mcp-client"] = id.ClientID
	}
	if id.RequestID != "" {
		h["x-request-id"] = id.RequestID
	}
	if id.Depth > 0 {
		h["x-supatype-hook-depth"] = strconv.Itoa(id.Depth)
	}
	if id.AfterPath != "" {
		h["x-supatype-after-path"] = id.AfterPath
	}
	return h
}

// settingsSQL is one SELECT of n set_config calls, evaluated left to right as PostgREST relies on.
func settingsSQL(n int) string {
	var b strings.Builder
	b.WriteString("SELECT ")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "pg_catalog.set_config($%d, $%d, true)", 2*i+1, 2*i+2)
	}
	return b.String()
}

func settingsArgs(s []setting) []any {
	args := make([]any, 0, 2*len(s))
	for _, kv := range s {
		args = append(args, kv.name, kv.value)
	}
	return args
}

// takeSlot waits up to AcquireTimeout for the caller's one connection slot (review M5). A caller whose
// previous call still holds it answers busy, as one that cannot get a pool connection does, so the pool
// is never held by one user and the MCP is told to retry after a second.
func (e *Executor) takeSlot(ctx context.Context, id Identity) (func(), error) {
	actx, cancel := context.WithTimeout(ctx, e.cfg.AcquireTimeout)
	defer cancel()
	release, err := e.slots.take(actx, slotKey(id, e.cfg.ProjectRef))
	if err == nil {
		return release, nil
	}
	if ctx.Err() == nil {
		return nil, errBusy()
	}
	return nil, err
}
