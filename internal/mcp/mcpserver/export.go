package mcpserver

import (
	"net/http"
	"net/url"
	"time"
)

// This file is what the app MCP (internal/mcp/appmcp) reuses from the Studio MCP: the limiter, the
// TTL cache, the query builder and a few helpers. Nothing here changes how the Studio MCP behaves.

// ClockSkew is how far a token's times may be off from this service's clock.
const ClockSkew = clockSkew

// Limiter caps calls in flight per key. A nil Limiter admits everything.
type Limiter = limiter

// NewLimiter returns a limiter of max per key. max below 1 means no limit, and is nil.
func NewLimiter(max int) *Limiter { return newLimiter(max) }

// Acquire takes a slot for the key. It returns the function that gives the slot back, and false
// when the key is at its cap.
func (l *limiter) Acquire(key string) (release func(), ok bool) { return l.acquire(Tenant(key)) }

// TTLCache keeps values for a while each, up to a limit. Its values are shared and never changed.
type TTLCache[K comparable, V any] = ttlCache[K, V]

// NewTTLCache returns a cache of at most limit entries. A nil clock means time.Now.
func NewTTLCache[K comparable, V any](limit int, clock func() time.Time) *TTLCache[K, V] {
	return newTTLCache[K, V](limit, clock)
}

// Get returns the value for k while it has not expired.
func (c *ttlCache[K, V]) Get(k K) (V, bool) { return c.get(k) }

// Put keeps v for k until expires.
func (c *ttlCache[K, V]) Put(k K, v V, expires time.Time) { c.put(k, v, expires) }

// Now is the cache's clock.
func (c *ttlCache[K, V]) Now() time.Time { return c.now() }

// HeadersHash is a hash of the tenant headers the identity carries, for cache keys.
func (id Identity) HeadersHash() [32]byte { return headersHash(id) }

// Redact removes the token from text, in case something echoed it.
func Redact(text, token string) string { return redact(text, token) }

// TrimBody shortens a gateway error body to what is passed on to an agent.
func TrimBody(b []byte) string { return trimBody(b) }

// GatewayDown returns err as the bare paused or unreachable error when it is one, else nil.
func GatewayDown(err error) error { return gatewayDown(err) }

// WriteJSONError writes {"error", "message"} with the status.
func WriteJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSONError(w, status, code, message)
}

// FilterOperators are the PostgREST operators a list filter may use.
func FilterOperators() []string { return append([]string(nil), filterOperators...) }

// MaxListLimit is the most records one list call returns.
const MaxListLimit = maxListLimit

// BuildListQuery validates a list request against the model's field names and turns it into query
// parameters, with the Studio MCP's rules: an allow-listed operator per filter, a field name for
// order, limit 1 to 100 (default 20) and offset 0 or more.
func BuildListQuery(model string, fields []string, filter map[string]string, order string, limit, offset *int) (url.Values, error) {
	detail := ModelDetail{ModelSummary: ModelSummary{Name: model}}
	for _, f := range fields {
		detail.Fields = append(detail.Fields, FieldSummary{Name: f})
	}
	return buildListQuery(detail, listQuery{Filter: filter, Order: order, Limit: limit, Offset: offset})
}

// ParseTotal reads the row total from a PostgREST Content-Range header, nil when unknown.
func ParseTotal(h http.Header) *int64 { return parseTotal(h) }

// TenantHeadersOf copies the Kong tenant headers a request carries.
func TenantHeadersOf(r *http.Request) http.Header { return tenantHeadersOf(r) }

// TenantHeadersFor is the tenant headers to send the gateway for a call made for p.
func TenantHeadersFor(p Project, r *http.Request) http.Header { return tenantHeadersFor(p, r) }
