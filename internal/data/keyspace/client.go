package keyspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
	schedspec "github.com/supatype/server/internal/schedules/spec"
	vkgo "github.com/valkey-io/valkey-go"
)

// ErrCircuitOpen is returned when the circuit breaker is open and requests
// are being shed to protect the keyspace from cascading failures.
var ErrCircuitOpen = errors.New("keyspace: circuit breaker open")

// TenantConfig holds routing and configuration for a single tenant,
// as written by the cloud provisioner and read by supatype-server in managed mode.
type TenantConfig struct {
	PostgRESTURL string `json:"postgrest_url,omitempty"`
	GraphQLURL   string `json:"graphql_url,omitempty"`
	StorageURL   string `json:"storage_url,omitempty"`
	AppMode      string `json:"app_mode,omitempty"`
	AppUpstream  string `json:"app_upstream,omitempty"`
	ViteDevURL   string `json:"vite_dev_url,omitempty"`
	AppStaticDir string `json:"app_static_dir,omitempty"`
	Schema       string `json:"schema,omitempty"`

	DatabaseURL    string `json:"databaseUrl,omitempty"`
	JWTSecret      string `json:"jwtSecret,omitempty"`
	AnonKey        string `json:"anonKey,omitempty"`
	ServiceRoleKey string `json:"serviceRoleKey,omitempty"`

	RealtimeEnabled  *bool  `json:"realtime_enabled,omitempty"`
	RealtimeURL      string `json:"realtime_url,omitempty"`
	FunctionsEnabled *bool  `json:"functions_enabled,omitempty"`

	// StorageEnabled and GraphQLEnabled switch those services off (or back on) for a managed tenant,
	// the managed counterpart of SUPATYPE_STORAGE_DISABLED and SUPATYPE_GRAPHQL_DISABLED. Nil says
	// nothing and leaves the server's start value in force.
	StorageEnabled *bool `json:"storage_enabled,omitempty"`
	GraphQLEnabled *bool `json:"graphql_enabled,omitempty"`

	FunctionsWorkerURL string            `json:"functions_worker_url,omitempty"`
	FunctionWorkerURLs map[string]string `json:"function_worker_urls,omitempty"`

	// Hooks is the model-hook map, table → event → config, as `supatype push` computes it.
	//
	// Cloud has no manifest file on disk, so without this a project's hooks are declared in its schema
	// and never called: the server would find nothing to dispatch and every hooked write would proceed
	// unvalidated, silently. Same shape as the manifest's field so one type describes both paths.
	Hooks map[string]proxy.TableHooks `json:"hooks,omitempty"`

	// Cache is the per-table cache declaration, table → what the schema permits, as
	// `supatype push` computes it.
	//
	// Beside Hooks and for the same reason: cloud has no manifest file on disk, so without this a
	// project's declaration never reaches the pod that enforces it. That direction matters more
	// here than it does for hooks: an absent declaration is read as "nothing may be cached"
	// (cacheceiling.Narrow), so a control plane that writes hooks and not cache would turn every
	// paid project's cache off and report the schema as the reason.
	Cache map[string]proxy.TableCache `json:"cache,omitempty"`

	// Tables is what `supatype push` records about each hooked table: per-event column opt-in,
	// restricted columns and primary key. Same shape and key as the manifest's `tables`.
	//
	// Beside Hooks for the same reason: cloud has no manifest file, so without this a managed
	// tenant's after hooks could not strip restricted columns and previous() would have no key.
	Tables map[string]proxy.TableMeta `json:"tables,omitempty"`

	// Models is the per-model summary (label, versions, fields), as `supatype push` computes it.
	// Same shape and key as the manifest's `models`. Cloud has no manifest file, so without it the
	// project MCP service has nothing to describe a managed tenant's models from.
	Models map[string]proxy.ModelMeta `json:"models,omitempty"`

	// MCPApp is the app MCP's entry (see proxy.AppMCP), as `supatype push` computes it. Same shape and key as
	// the manifest's `mcp_app`. Cloud has no manifest file, so without it the gateway never learns that the
	// project turned the app MCP on and answers app_mcp_off.
	MCPApp *proxy.AppMCP `json:"mcp_app,omitempty"`

	// Integrations, Sources and Erasure are the three integration maps (see the manifest fields of the
	// same names), as `supatype push` computes them. Same shapes and keys as the manifest's. Cloud has
	// no manifest file, so without them a managed project's integrations are declared and never served.
	// Secrets are named here as variable names only; a value never enters the tenant config.
	Integrations map[string]spec.Integration `json:"integrations,omitempty"`
	Sources      map[string]spec.Source      `json:"sources,omitempty"`
	Erasure      map[string]spec.Erasure     `json:"erasure,omitempty"`

	// Schedules are the timed jobs (see the manifest field of the same name), as `supatype push`
	// computes them. Cloud has no manifest file, so without them a managed project's jobs never run.
	Schedules map[string]schedspec.Schedule `json:"schedules,omitempty"`

	// FunctionCORS is the manifest field of the same name, as `supatype push` computes it. Without it
	// a managed project's per-function CORS would never reach its gateway.
	FunctionCORS proxy.FunctionCORSMap `json:"function_cors,omitempty"`

	// Webhooks are the schema-declared outbound webhooks (see the manifest field of the same name),
	// as `supatype push` computes them. Cloud has no manifest file, so without them a managed
	// project's webhook declarations never reach its sender.
	Webhooks proxy.Webhooks `json:"webhooks,omitempty"`

	// Emails are the declared emails (see the manifest field of the same name), as `supatype push`
	// computes them. Cloud has no manifest file, so without them a managed project sends none.
	Emails proxy.Emails `json:"emails,omitempty"`

	// SiteRebuild and SiteRebuildTarget are the tables whose changes rebuild the project's static sites
	// and where the request goes (see the manifest fields of the same names), as `supatype push`
	// computes them. Cloud has no manifest file, so without them a managed project's published content
	// never rebuilds its site. Secrets are named here as variable names only, never as values.
	SiteRebuild       map[string]proxy.TableSiteRebuild `json:"site_rebuild,omitempty"`
	SiteRebuildTarget *proxy.SiteRebuildTarget          `json:"site_rebuild_target,omitempty"`

	// Limits are the plan limits (see proxy.RouteLimits), merged into the manifest. Keys written by
	// the control plane: limits.functions_timeout_ms and limits.functions_first_byte_ms.
	Limits *proxy.RouteLimits `json:"limits,omitempty"`

	// Validators is the per-field validator map, table then column, as `supatype push` computes
	// it. Same shape and key as the manifest's `validators`. Without it a managed tenant's field
	// validators never ran: the schema said the field was checked and every write went through.
	Validators map[string]proxy.TableValidators `json:"validators,omitempty"`

	// CorsAllowedOrigins is merged into the route manifest when present.
	CorsAllowedOrigins []string `json:"cors_allowed_origins,omitempty"`

	// FrameAncestors is merged into the route manifest when present (see proxy.RouteManifest).
	FrameAncestors []string `json:"frame_ancestors,omitempty"`

	// SiteCredit is merged into the route manifest when present (see proxy.RouteManifest).
	SiteCredit *bool `json:"site_credit,omitempty"`

	// Site is the live static site deployment (see proxy.SiteRef), merged into the manifest.
	Site *proxy.SiteRef `json:"site,omitempty"`

	// PublicEnv is the project's public static site values (see proxy.RouteManifest.PublicEnv),
	// merged into the manifest.
	PublicEnv map[string]string `json:"public_env,omitempty"`

	StaticCacheHTML         string            `json:"static_cache_html,omitempty"`
	StaticCacheHashedAssets string            `json:"static_cache_hashed_assets,omitempty"`
	StaticCachePrefixes     map[string]string `json:"static_cache_prefixes,omitempty"`

	// RestCacheEnabled gates keyspace-backed REST GET caching on Cloud (false on free tier).
	RestCacheEnabled *bool `json:"rest_cache_enabled,omitempty"`

	// RevokedAPIKeyIDs are the api_key_id claims the gateway refuses on every route. Cloud writes
	// them from cloud.api_keys.revoked_at and rebuilds the config when a key is revoked.
	RevokedAPIKeyIDs []string `json:"revoked_api_key_ids,omitempty"`
}

// RestCacheOffered returns whether server-side REST caching is offered for this tenant.
// When unset on a managed pod, defaults to false (fail closed for Cloud cost control).
func (tc *TenantConfig) RestCacheOffered() bool {
	if tc == nil || tc.RestCacheEnabled == nil {
		return false
	}
	return *tc.RestCacheEnabled
}

const (
	readTimeout     = 100 * time.Millisecond
	cbFailThreshold = 3
	cbOpenDuration  = 30 * time.Second
)

// conn wraps a valkey-go client with a simple circuit breaker.
// After cbFailThreshold consecutive errors the circuit opens and all
// requests return ErrCircuitOpen immediately. After cbOpenDuration the
// circuit enters half-open state: one probe request is allowed through.
//
// The library stays valkey-go after the rename because what it speaks is RESP,
// and both backends answer it: pg_keyspace inside Postgres, or a Valkey or
// Redis server where one is configured.
type conn struct {
	vc vkgo.Client

	// keys is the layout the login this client sent implies; see KeyLayout.
	keys KeyLayout

	mu          sync.Mutex
	failures    int
	circuitOpen bool
	openAt      time.Time

	// probeInFlight prevents concurrent half-open probes.
	probeInFlight atomic.Bool
}

// ErrAuthFailed is wrapped into the error New returns when the keyspace
// refused the credentials, or wanted some and was sent none. It is told apart
// from an unreachable address because the remedy is a setting, not a network.
var ErrAuthFailed = errors.New("keyspace: authentication failed")

// Auth is the credential pair sent on every connection. The zero value sends
// no AUTH, which is what a keyspace without a password expects.
type Auth struct {
	Username string
	Password string

	// Keys is how this login names its keys. A tenant-scoped login sends them
	// relative, since the keyspace prefixes its tenant; see KeyLayout.
	Keys KeyLayout
}

// New creates a Client connected to addr (e.g. "127.0.0.1:6379").
//
// It dials eagerly, so wrong credentials are reported here, once, at startup,
// rather than as a failure on every request.
func New(addr string, auth Auth) (Client, error) {
	vc, err := vkgo.NewClient(clientOption(addr, auth))
	if err != nil {
		return nil, connectError(addr, err)
	}
	return &conn{vc: vc, keys: auth.Keys}, nil
}

// clientOption builds the valkey-go options for addr.
//
// The credentials go in the options rather than through a one-off AUTH because
// valkey-go applies its options on every connection it opens: the first, each
// reconnect, and the dedicated connections it keeps for blocking commands. It
// sends them as HELLO 3 AUTH, falling back to AUTH on a RESP2 server.
func clientOption(addr string, auth Auth) vkgo.ClientOption {
	opt := vkgo.ClientOption{InitAddress: []string{addr}}
	if auth.Password != "" {
		opt.Username = auth.Username
		opt.Password = auth.Password
	}
	return opt
}

// authReplies are the error prefixes a RESP server answers a refused login
// with: WRONGPASS for credentials it does not accept, NOAUTH for a connection
// that sent none to a server that requires them.
var authReplies = []string{"WRONGPASS", "NOAUTH"}

// connectError names the address and, when the server refused the login, says
// so. The server's reply is kept for detail; it never echoes the password. It
// names no variable, since the platform and project keyspaces are set by
// different ones and the caller's log line says which keyspace this was.
func connectError(addr string, err error) error {
	for _, prefix := range authReplies {
		if strings.HasPrefix(err.Error(), prefix) {
			return fmt.Errorf("%w at %s (check the keyspace username and password): %w",
				ErrAuthFailed, addr, err)
		}
	}
	return fmt.Errorf("keyspace: connect %s: %w", addr, err)
}

// Available reports that this client talks to a real keyspace.
func (c *conn) Available() bool { return true }

// Layout reports the layout this client names its keys in.
func (c *conn) Layout() KeyLayout { return c.keys }

// GetTenantConfig fetches the TenantConfig for ref from the keyspace.
// The key is KeyConfig in this client's layout.
//
// Returns ErrCircuitOpen if the circuit breaker is open.
// Returns (nil, nil) when the key is absent (cache miss).
// Returns (nil, err) if the value cannot be decoded.
func (c *conn) GetTenantConfig(ctx context.Context, ref string) (*TenantConfig, error) {
	if err := c.checkCircuit(); err != nil {
		return nil, err
	}

	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()

	key := c.keys.Tenant(ref, KeyConfig)
	data, err := c.vc.Do(rctx, c.vc.B().Get().Key(key).Build()).AsBytes()
	if err != nil {
		if vkgo.IsValkeyNil(err) {
			c.recordSuccess()
			return nil, nil
		}
		c.recordError(rctx)
		return nil, fmt.Errorf("keyspace: GET %s: %w", key, err)
	}

	var cfg TenantConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("keyspace: unmarshal %s: %w", key, err)
	}

	c.recordSuccess()
	return &cfg, nil
}

// GetBytes fetches a raw byte value by key.
func (c *conn) GetBytes(ctx context.Context, key string) ([]byte, error) {
	if err := c.checkCircuit(); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	data, err := c.vc.Do(rctx, c.vc.B().Get().Key(key).Build()).AsBytes()
	if err != nil {
		if vkgo.IsValkeyNil(err) {
			c.recordSuccess()
			return nil, nil
		}
		c.recordError(rctx)
		return nil, fmt.Errorf("keyspace: GET %s: %w", key, err)
	}
	c.recordSuccess()
	return data, nil
}

// SetBytes stores raw bytes with an optional TTL (seconds). ttlSeconds <= 0 means no expiry.
func (c *conn) SetBytes(ctx context.Context, key string, value []byte, ttlSeconds int) error {
	if err := c.checkCircuit(); err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	// Built twice rather than once and adjusted: a valkey-go builder is
	// single-use and recycles the command, so holding one and calling Build
	// again returns something already sent.
	var cmd vkgo.Completed
	if ttlSeconds > 0 {
		cmd = c.vc.B().Set().Key(key).Value(string(value)).Ex(time.Duration(ttlSeconds) * time.Second).Build()
	} else {
		cmd = c.vc.B().Set().Key(key).Value(string(value)).Build()
	}
	return c.run(rctx, "SET", key, cmd)
}

// Del deletes one or more keys.
func (c *conn) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := c.checkCircuit(); err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	result := c.vc.Do(rctx, c.vc.B().Del().Key(keys...).Build())
	if err := result.Error(); err != nil {
		c.recordError(rctx)
		return fmt.Errorf("keyspace: DEL %v: %w", keys, err)
	}
	c.recordSuccess()
	return nil
}

// AddToExpiringSet adds member to the set at key and sets the set to expire at
// expireAt.
//
// This is the monthly-active-user tally: one set per organisation per day, whose
// members are dedupe keys. The cloud gateway used to hold its own valkey-go
// client to issue SADD and EXPIREAT directly, which made it a third connection
// with no circuit breaker; naming the operation lets it share this one.
//
// The expiry is reapplied on every add. Setting it once on creation would risk a
// set that never expires if the process died between the two commands.
//
// An expiry the set cannot carry is refused before anything is sent, and before
// the circuit is consulted, since it is the caller's mistake and not the
// server's. See CheckExpireAt.
func (c *conn) AddToExpiringSet(ctx context.Context, key, member string, expireAt time.Time) error {
	if err := CheckExpireAt(expireAt, time.Now()); err != nil {
		return fmt.Errorf("keyspace: EXPIREAT %s: %w", key, err)
	}
	if err := c.checkCircuit(); err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	if err := c.run(rctx, "SADD", key, c.vc.B().Sadd().Key(key).Member(member).Build()); err != nil {
		return err
	}
	return c.run(rctx, "EXPIREAT", key, c.vc.B().Expireat().Key(key).Timestamp(expireAt.Unix()).Build())
}

// maxExpireAtUnix is the latest EXPIREAT, in seconds, whose milliseconds still
// fit in an int64. Valkey and pg_keyspace both refuse anything later with
// "invalid expire time".
const maxExpireAtUnix int64 = math.MaxInt64 / 1000

// CheckExpireAt refuses an expiry a set cannot carry. One at or before now
// deletes the key on every RESP server, so the member just added and every one
// already in the set would be gone with no error. It is compared in whole
// seconds because that is what EXPIREAT sends: an expiry half a second away
// truncates to now. One past maxExpireAtUnix is answered differently by each
// server, so it is not left to them.
func CheckExpireAt(expireAt, now time.Time) error {
	if expireAt.Unix() <= now.Unix() {
		return fmt.Errorf("expiry %d is not in the future", expireAt.Unix())
	}
	if expireAt.Unix() > maxExpireAtUnix {
		return fmt.Errorf("expiry %d is past the latest a server can hold (%d)", expireAt.Unix(), maxExpireAtUnix)
	}
	return nil
}

// run sends one command whose reply carries nothing but success or failure, and
// feeds the outcome to the circuit breaker.
func (c *conn) run(ctx context.Context, name, key string, cmd vkgo.Completed) error {
	if err := c.vc.Do(ctx, cmd).Error(); err != nil {
		c.recordError(ctx)
		return fmt.Errorf("keyspace: %s %s: %w", name, key, err)
	}
	c.recordSuccess()
	return nil
}

// ScanPage scans keys matching pattern starting at cursor. count is a hint per page.
func (c *conn) ScanPage(ctx context.Context, cursor uint64, pattern string, count int) (keys []string, next uint64, err error) {
	if err := c.checkCircuit(); err != nil {
		return nil, 0, err
	}
	if count <= 0 {
		count = 50
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	entry, err := c.vc.Do(rctx, c.vc.B().Scan().Cursor(cursor).Match(pattern).Count(int64(count)).Build()).AsScanEntry()
	if err != nil {
		c.recordError(rctx)
		return nil, 0, fmt.Errorf("keyspace: SCAN: %w", err)
	}
	c.recordSuccess()
	return entry.Elements, entry.Cursor, nil
}

// TTLSeconds returns remaining TTL for key, or -1 when no expiry, -2 when missing.
func (c *conn) TTLSeconds(ctx context.Context, key string) (int, error) {
	if err := c.checkCircuit(); err != nil {
		return 0, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	n, err := c.vc.Do(rctx, c.vc.B().Ttl().Key(key).Build()).AsInt64()
	if err != nil {
		c.recordError(rctx)
		return 0, fmt.Errorf("keyspace: TTL %s: %w", key, err)
	}
	c.recordSuccess()
	return int(n), nil
}

// Close shuts down the underlying RESP client.
func (c *conn) Close() {
	c.vc.Close()
}

func (c *conn) checkCircuit() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.circuitOpen {
		return nil
	}

	if time.Since(c.openAt) >= cbOpenDuration {
		// Half-open: allow one probe if none is in flight.
		if c.probeInFlight.CompareAndSwap(false, true) {
			return nil
		}
		return ErrCircuitOpen
	}

	return ErrCircuitOpen
}

// recordError counts a failed command, unless the caller gave up on it: clients that disconnect say
// nothing about the keyspace, and three of them in a row used to stop it for everyone.
func (c *conn) recordError(ctx context.Context) {
	if errors.Is(ctx.Err(), context.Canceled) {
		c.probeInFlight.Store(false)
		return
	}
	c.recordFailure()
}

func (c *conn) recordFailure() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.probeInFlight.Store(false)
	c.failures++
	if c.failures >= cbFailThreshold {
		c.circuitOpen = true
		c.openAt = time.Now()
	}
}

func (c *conn) recordSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.failures = 0
	c.circuitOpen = false
	c.probeInFlight.Store(false)
}

// Subscribe listens on channel with a dedicated connection until ctx is done or the connection
// drops. The dedicated connection carries the same login as every other, so a scoped login's
// channel is prefixed with its tenant by the keyspace, as its keys are.
//
// The circuit breaker is not consulted: it sheds request load, and a subscription is one long-lived
// connection whose failure the caller answers by subscribing again.
func (c *conn) Subscribe(ctx context.Context, channel string, onSubscribed, onMessage func()) error {
	return c.SubscribeMessages(ctx, channel, onSubscribed, func(string) { onMessage() })
}

// SubscribeMessages is Subscribe for a listener that needs what was published, not only that
// something was. onMessage is given each message's payload and must not block.
func (c *conn) SubscribeMessages(ctx context.Context, channel string, onSubscribed func(), onMessage func(payload string)) error {
	dc, release := c.vc.Dedicate()
	defer release()
	// Closed before it is released: a connection still subscribed must not go back to the pool.
	defer dc.Close()
	ended := dc.SetPubSubHooks(vkgo.PubSubHooks{
		OnMessage: func(m vkgo.PubSubMessage) { onMessage(m.Message) },
	})
	// The reply to SUBSCRIBE is the confirmation. pg_keyspace's never reaches OnSubscription (seen
	// against a real one), so the hook is not relied on for it.
	if err := dc.Do(ctx, dc.B().Subscribe().Channel(channel).Build()).Error(); err != nil {
		return fmt.Errorf("keyspace: SUBSCRIBE %s: %w", channel, err)
	}
	onSubscribed()
	select {
	case err := <-ended:
		return subscriptionEnded(channel, err)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// subscriptionEnded is the error for a subscription whose connection ended. The connection reports
// no error of its own when it is closed deliberately; the caller still needs one to subscribe again.
func subscriptionEnded(channel string, err error) error {
	if err == nil {
		err = errors.New("connection closed")
	}
	return fmt.Errorf("keyspace: subscription to %s ended: %w", channel, err)
}
