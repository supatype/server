package restcache

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/cacheceiling"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioctx"
	"github.com/supatype/server/internal/tablefeed"
)

// statusHeader tells the caller what the cache did: HIT, MISS, or BYPASS when
// caching was asked for and could not be done.
const statusHeader = "X-Supatype-Cache-Status"

// IdentityScoped answers which tables have a read rule that varies by caller.
//
// Taken as a value rather than reached for through the package that computes
// it, so the check that keeps one caller's rows out of another's cache entry
// can be stated in a test rather than arranged in a schema.
type IdentityScoped func(ctx context.Context) (map[string]bool, bool)

// Deps is what the cache needs to decide and to store.
type Deps struct {
	Store apiconfig.Store
	// Cache is where cached responses are stored: the project's own keyspace.
	Cache keyspace.Client
	// Tenants is where the tenant configuration is read from, which is what
	// decides whether this project is offered the cache at all. On a split
	// deployment that is the platform keyspace, a different server from Cache.
	//
	// Nil means "the same place as Cache", which is the single-keyspace
	// deployment and was the only shape before the split.
	Tenants        keyspace.Client
	Config         *config.Config
	SchemaFor      func(*http.Request) string
	MaxRowsFor     func(*http.Request) string
	IdentityScoped IdentityScoped

	// Declared is what this request's schema permits caching, per table: the ceiling the stored
	// allowlist is chosen from (§13.2).
	//
	// Consulted on every request rather than only when the allowlist is written, because the two
	// move independently. A push that drops a model's `cache` block lowers the ceiling and does
	// not touch the allowlist, and without this every read after it would still be served from a
	// cache the schema no longer permits.
	//
	// Nil, or a nil return, is "nothing may be cached", the same reading cacheceiling.Narrow
	// takes on the write path. Treating an absent declaration as permission would make an old
	// manifest an open door, and would let the two paths disagree about the same project.
	Declared func(*http.Request) map[string]proxy.TableCache

	// Stats counts what the cache did, per table. Nil is allowed and means the
	// outcomes are not counted; see Counter.
	Stats *Counter

	// Invalidation tells the cache which tables an answer depends on and whether any of them changed
	// since it was kept. A write that did not go through REST (psql, a trigger, a function) reaches the
	// cache only this way, so nil is not "no invalidation needed": it is "no way to know", and nothing
	// is cached.
	Invalidation Invalidation
}

// Invalidation is what makes a cached answer stop matching when the tables it was read from change.
type Invalidation interface {
	// Dependencies is the part of the cache key for an answer read from these tables of schema. When
	// the answer must not come from, or go to, the cache it returns an empty part and the reason.
	// It must answer from memory: it runs on every cacheable request, hits included.
	Dependencies(schema string, read tablefeed.Read) (part, reason string)
}

// declaredCache is this request's ceiling, or nil when there is none to read.
func (d Deps) declaredCache(req *http.Request) map[string]proxy.TableCache {
	if d.Declared == nil {
		return nil
	}
	return d.Declared(req)
}

// tenants is where the tenant configuration is read from, falling back to the
// store when no separate keyspace was given.
func (d Deps) tenants() keyspace.Client {
	if d.Tenants != nil {
		return d.Tenants
	}
	return d.Cache
}

// plan is what the cache decided to do with one request.
//
// tenant and table are carried even though the key already contains both: the
// key is a hash, and the counter needs them in the clear.
type plan struct {
	key    string
	ttl    int
	tenant string
	table  string
	scope  string
}

// Middleware caches opt-in GET/HEAD /rest/v1 responses in the keyspace.
func Middleware(d Deps, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p, cacheable, bypassed := d.planFor(req)
		if !cacheable {
			if bypassed {
				w.Header().Set(statusHeader, "BYPASS")
			}
			next.ServeHTTP(w, req)
			return
		}

		served, healthy := tryServeHit(req.Context(), d.Cache, w, req, p.key, p.ttl)
		if healthy && served {
			d.Stats.Record(p.tenant, p.table, OutcomeHit, "")
			return
		}
		d.serveAndStore(w, req, next, p, healthy)
	})
}

// planFor decides whether this request may be served from, or added to, the
// cache.
//
// The second result is false when it may not. The third says the caller asked
// for caching and should be told it did not happen, which is not the same as a
// request that never wanted it.
//
// Nothing the Studio proxy forwards is cached. A request acting as Studio reads
// past the app's row rules under the caller's own identity key, so an entry
// would later serve those rows to their app. The proxy marks the request context
// rather than the cache inferring Studio from the token.
func (d Deps) planFor(req *http.Request) (p plan, cacheable, bypassed bool) {
	if !cacheableMethod(req.Method) || studioctx.IsProxied(req.Context()) {
		return plan{}, false, false
	}

	clientMaxAge := ParseClientMaxAge(req.Header)
	asked := clientMaxAge > 0

	// Resolved before the first refusal so a bypass can be attributed. Both are
	// string work on what is already in hand, and the tenant ref is what every
	// count is filed under.
	tenant := TenantRef(req, d.Config.ManagedProjectRef, d.Config.VerifiesTenantHeader())
	table := RestTableFromPath(req.URL.Path)

	// A request that did not ask to be cached is not counted anywhere below:
	// every bypass recorded here is one a caller wanted and did not get.
	bypass := func(reason string) {
		if asked {
			d.Stats.Record(tenant, table, OutcomeBypass, reason)
		}
	}

	if offered, reason := serverCacheOffer(req.Context(), d.Config, d.tenants(), req); !offered {
		bypass(reason)
		return plan{}, false, asked
	}

	restCfg, err := d.Store.Get(req.Context())
	if err != nil {
		// Counted but not reported in the header, which is not an inconsistency:
		// the caller was not refused, the request simply went uncached, while
		// the operator reading the report is the one who needs to see that it
		// keeps happening.
		logrus.WithError(err).Warn("restcache: api config read failed, bypassed")
		bypass(ReasonConfigUnreadable)
		return plan{}, false, false
	}

	// The ceiling first: a table the schema does not declare is not "off", it is not permitted, and
	// that is a different thing to tell someone. Checked before the allowlist so the reason names
	// the constraint they would have to change rather than the box they already ticked.
	permitted, declared := cacheceiling.Permits(d.declaredCache(req), table)
	if !declared {
		bypass(ReasonNotDeclared)
		// Counted, not announced. The BYPASS header means the cache was asked for and could not
		// be run at all; a table that is simply not cacheable is a configuration answer, and it
		// reaches its audience through the per-table report rather than a response header on
		// every request. Same treatment the runtime allowlist already gets below.
		return plan{}, false, false
	}

	tableCfg, tableAllowed := restCfg.Rest.TableCacheAllowed(table)
	ttl := EffectiveTTL(cacheceiling.CapTTL(restCfg.Rest.CacheMaxTTL, permitted), clientMaxAge, tableAllowed)
	if ttl <= 0 || d.Cache == nil {
		if d.Cache == nil {
			bypass(ReasonUnavailable)
		} else {
			bypass(ReasonTableNotCached)
		}
		return plan{}, false, asked && d.Cache == nil
	}

	schema := d.SchemaFor(req)
	deps, reason := d.dependencyPart(req, schema, table)
	if reason != "" {
		bypass(reason)
		return plan{}, false, asked
	}

	usePublic := d.publicScope(req, table, tableCfg.AllowPublic && permitted.Public)
	return plan{
		key: BuildKey(keyParts{
			Tenant:   tenant,
			Schema:   schema,
			Method:   req.Method,
			Path:     req.URL.Path,
			RawQuery: req.URL.RawQuery,
			AuthHash: IdentityForCache(req, d.Config.JWTSecrets(), usePublic),
			Accept:   req.Header.Get("Accept"),
			Range:    req.Header.Get("Range"),
			Language: req.Header.Get("Accept-Language"),
			MaxRows:  d.MaxRowsFor(req),
			Prefer:   strings.Join(req.Header.Values("Prefer"), "\n"),
			Deps:     deps,
		}),
		ttl:    ttl,
		tenant: tenant,
		table:  table,
		scope:  cacheScopeLabel(usePublic),
	}, true, false
}

// dependencyPart is the part of the key that changes when a table the answer was read from changes.
//
// What is read is the path's table, every table the select embeds, and every column name used. A request for
// a profile other than the one the key is for is answered from another schema. A path that names no table
// (an rpc call, whose body can read anything) or a select that cannot be read is not cacheable.
func (d Deps) dependencyPart(req *http.Request, schema, table string) (part, reason string) {
	if d.Invalidation == nil {
		return "", ReasonInvalidationUnconfigured
	}
	if table == "" {
		return "", ReasonSelectNotCacheable
	}
	for _, h := range []string{"Accept-Profile", "Content-Profile"} {
		if p := strings.TrimSpace(req.Header.Get(h)); p != "" && p != schema {
			return "", ReasonProfileMismatch
		}
	}
	read, ok := ReadOf(table, req.URL.RawQuery)
	if !ok {
		return "", ReasonSelectNotCacheable
	}
	return d.Invalidation.Dependencies(schema, read)
}

// publicScope decides whether one cache entry may be shared across callers.
//
// A public-scoped entry is keyed "global", so every caller shares one response.
// That is only safe when the table's read rule gives every caller the same
// answer. `allow_public` on a table whose rule depends on the caller would
// serve the first requester's rows to everyone until the TTL expires, which is
// a cross-user exposure through a config flag.
//
// Downgraded to per-identity scope rather than refused: the request still
// returns correct data, just with a less-shared cache entry. A misconfiguration
// should not become an outage.
func (d Deps) publicScope(req *http.Request, table string, tableAllowsPublic bool) bool {
	if !ParseClientPublic(req.Header) {
		return false
	}
	if !tableAllowsPublic {
		logrus.WithField("table", table).Debug("restcache: public flag ignored: allow_public is false")
		return false
	}
	if elevatedCaller(req) {
		logrus.WithField("table", table).Debug("restcache: public flag ignored: elevated caller")
		return false
	}
	if !d.publicScopeSafe(req, table) {
		logrus.WithField("table", table).
			Warn("restcache: allow_public ignored: a table this request reads depends on the caller, " +
				"so a shared cache entry would serve one caller's rows to another")
		return false
	}
	return true
}

// publicScopeSafe reports whether a response may share one entry: every table it
// reads, the path's and each embedded one, must answer all callers alike.
//
// Fails safe: when the classification cannot be read at all, no table is
// treated as publicly cacheable. "We could not check" is not a reason to start
// sharing responses between users.
func (d Deps) publicScopeSafe(req *http.Request, table string) bool {
	if d.IdentityScoped == nil {
		return false
	}
	embedded, readable := EmbeddedTables(req.URL.RawQuery)
	tables, ok := d.IdentityScoped(req.Context())
	if !readable || !ok {
		return false
	}
	for _, name := range append(embedded, table) {
		// An unknown table (a view, or something created outside the schema) has
		// unknown rules, so it does not get shared caching.
		if identityDependent, known := tables[name]; !known || identityDependent {
			return false
		}
	}
	return true
}

// serveAndStore runs the upstream, relays its answer, and caches it if it may
// be cached.
//
// healthy is whether the cache could be read. It carries into the reported
// status because MISS and BYPASS say different things: MISS means the answer
// was not there, BYPASS means the cache did not work. A read that failed is
// the second even if the write that follows it succeeds.
func (d Deps) serveAndStore(w http.ResponseWriter, req *http.Request, next http.Handler, p plan, healthy bool) {
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, req)

	for name, values := range rec.Header() {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}

	label := "MISS"
	reason := ""
	if !healthy {
		label, reason = "BYPASS", ReasonCacheUnhealthy
	}
	if storable(rec) {
		entry := Entry{
			StatusCode:  rec.Code,
			ContentType: rec.Header().Get("Content-Type"),
			Body:        rec.Body.Bytes(),
			CachedAt:    time.Now().UTC(),
			Table:       p.table,
			Scope:       p.scope,
			Method:      req.Method,
			Path:        req.URL.Path,
			RawQuery:    req.URL.RawQuery,
		}
		if err := storeEntry(req.Context(), d.Cache, p.key, entry, p.ttl); err != nil {
			warnUnlessDown(err, "restcache: keyspace SET failed")
			label, reason = "BYPASS", ReasonStoreFailed
		}
		w.Header().Set("Vary", VaryHeader(req))
	}

	// The counter follows the header rather than the internals: what a caller
	// was told happened is what the report should say happened.
	if label == "MISS" {
		d.Stats.Record(p.tenant, p.table, OutcomeMiss, "")
	} else {
		d.Stats.Record(p.tenant, p.table, OutcomeBypass, reason)
	}

	w.Header().Set(statusHeader, label)
	w.WriteHeader(rec.Code)
	if req.Method != http.MethodHead {
		_, _ = w.Write(rec.Body.Bytes())
	}
}

// storable reports whether a recorded response may be kept.
//
// A Set-Cookie makes the response caller-specific whatever the table config
// says, and a body over the cap is not worth the memory.
func storable(rec *httptest.ResponseRecorder) bool {
	return cacheableStatus(rec.Code) &&
		rec.Header().Get("Set-Cookie") == "" &&
		rec.Body.Len() <= maxCacheBodyBytes
}

// tryServeHit answers from the cache if it can.
//
// served says the response has been written. ok says the cache itself was
// usable: a keyspace that will not answer, or an entry that will not decode, is
// a bypass rather than a miss, because a miss implies the cache is working.
func tryServeHit(ctx context.Context, vk keyspace.Client, w http.ResponseWriter, req *http.Request, key string, ttl int) (served, ok bool) {
	raw, err := vk.GetBytes(ctx, key)
	if err != nil {
		warnUnlessDown(err, "restcache: keyspace GET failed")
		return false, false
	}
	if raw == nil {
		return false, true
	}
	entry, err := DecodeEntry(raw)
	if err != nil {
		logrus.WithError(err).Warn("restcache: corrupt cache entry, bypassed")
		return false, false
	}
	age := int(time.Since(entry.CachedAt).Seconds())
	if age >= ttl {
		return false, true
	}

	if entry.ContentType != "" {
		w.Header().Set("Content-Type", entry.ContentType)
	}
	w.Header().Set(statusHeader, "HIT")
	w.Header().Set("Age", strconv.Itoa(age))
	w.Header().Set("Vary", VaryHeader(req))
	w.WriteHeader(entry.StatusCode)
	if req.Method != http.MethodHead && len(entry.Body) > 0 {
		_, _ = w.Write(entry.Body)
	}
	return true, true
}

// warnUnlessDown logs a keyspace read or write that failed, unless it failed for want of any
// connection: the server said that once at start, and the caller's BYPASS header says it again.
// Logged per request, it was two "keyspace: not configured" lines for every cached request, even
// after a refused login (0.9.2 release test round 2, R2-S13).
func warnUnlessDown(err error, msg string) {
	if !keyspace.Down(err) {
		logrus.WithError(err).Warn(msg)
	}
}

func storeEntry(ctx context.Context, vk keyspace.Client, key string, entry Entry, ttl int) error {
	raw, err := marshalEntry(entry)
	if err != nil {
		return err
	}
	return vk.SetBytes(ctx, key, raw, ttl)
}
