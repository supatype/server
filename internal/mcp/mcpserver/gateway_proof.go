package mcpserver

import (
	"net/http"
	"time"

	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

// GatewayKeys gives the MCP gateway key a project's gateway checks this service's calls with
// (internal/mcpproof). The gateway accepts an MCP token only on a call proved with it, so a token
// taken from a client is no use without going through this service.
type GatewayKeys interface {
	// KeyFor is the key for the tenant a call is for, the X-Supatype-Tenant header it carries.
	KeyFor(tenant string) string
}

// FixedGatewayKey is the one key of a deployment that serves one project (self-host).
type FixedGatewayKey string

// KeyFor returns the key whatever the tenant.
func (k FixedGatewayKey) KeyFor(string) string { return string(k) }

// VersionedGatewayKeys is a GatewayKeys whose tenant keys have versions (Supatype Cloud). A gateway that
// refuses a proof says which version it holds (mcpproof.KeyVersionHeader), and HTTPUpstream sends the call
// once more with a proof for that version.
type VersionedGatewayKeys interface {
	GatewayKeys
	// Version is the key version the tenant's calls are proved at: 1 until a gateway says otherwise.
	Version(tenant string) int
	// KeyAt is the tenant's key at a version.
	KeyAt(tenant string, version int) string
	// Learn records that the tenant's gateway holds version, when that is higher than the one known.
	Learn(tenant string, version int)
}

// DerivedGatewayKeys derives each tenant's key from the master (Supatype Cloud), so this service
// holds one value and each tenant gateway only its own key. Make it with NewDerivedGatewayKeys: a literal
// has no version memory and stays at version 1.
type DerivedGatewayKeys struct {
	Master   []byte
	versions *keyVersions
}

// NewDerivedGatewayKeys is DerivedGatewayKeys over master, remembering up to limit tenants' key versions
// (DefaultKeyVersionLimit when limit is below 1).
func NewDerivedGatewayKeys(master []byte, limit int) DerivedGatewayKeys {
	return DerivedGatewayKeys{Master: master, versions: newKeyVersions(limit)}
}

// KeyFor derives the tenant's key at the version known for it. A call with no tenant gets no key.
func (k DerivedGatewayKeys) KeyFor(tenant string) string {
	return k.KeyAt(tenant, k.Version(tenant))
}

// Version is the tenant's known key version, 1 when none is known.
func (k DerivedGatewayKeys) Version(tenant string) int {
	if k.versions == nil || tenant == "" {
		return 1
	}
	return k.versions.get(tenant)
}

// KeyAt derives the tenant's key at version. A call with no tenant gets no key.
func (k DerivedGatewayKeys) KeyAt(tenant string, version int) string {
	if tenant == "" {
		return ""
	}
	return mcpproof.TenantKeyVersion(k.Master, tenant, version)
}

// Learn remembers a higher version for the tenant. It never lowers one.
func (k DerivedGatewayKeys) Learn(tenant string, version int) {
	if k.versions != nil && tenant != "" {
		k.versions.raise(tenant, version)
	}
}

// proofInput is what a gateway proof is built from besides the request itself.
type proofInput struct {
	token        string
	body         []byte
	withoutToken bool
	now          time.Time
}

// proveGatewayRequest adds the proof for hreq, built from what goes on the wire: the method, the
// request target as sent, the tenant header, the bearer token and the body bytes. It proves at the key
// version known for the tenant.
func proveGatewayRequest(hreq *http.Request, keys GatewayKeys, token string, body []byte, withoutToken bool, now time.Time) {
	signGatewayRequest(hreq, keys, proofInput{token: token, body: body, withoutToken: withoutToken, now: now}, 0)
}

// signGatewayRequest is proveGatewayRequest at a given key version, 0 meaning the one known. It returns
// the version it proved at, or 0 when it added no proof or the keys have no versions.
func signGatewayRequest(hreq *http.Request, keys GatewayKeys, in proofInput, version int) int {
	if keys == nil || (in.token == "" && !in.withoutToken) {
		return 0
	}
	tenant := hreq.Header.Get(modes.TenantHeader)
	key, used := keyAt(keys, tenant, version)
	if key == "" {
		return 0
	}
	call := mcpproof.Call{Method: hreq.Method, Target: hreq.URL.RequestURI(), Tenant: tenant, Token: in.token, Body: in.body}
	hreq.Header.Set(mcpproof.Header, mcpproof.Sign(key, call, in.now))
	return used
}

// keyAt is the key to prove with and the version it is at (0 for keys that have none).
func keyAt(keys GatewayKeys, tenant string, version int) (string, int) {
	vk, ok := keys.(VersionedGatewayKeys)
	if !ok {
		return keys.KeyFor(tenant), 0
	}
	if version < 1 {
		version = vk.Version(tenant)
	}
	return vk.KeyAt(tenant, version), version
}

// newerKeyVersion reads the key version a gateway refusal names, when the refusal is a 401 that names one
// higher than used. A malformed header, an equal or a lower number is no reason to try again.
func newerKeyVersion(resp UpstreamResponse, used int) (int, bool) {
	if used < 1 || resp.Status != http.StatusUnauthorized {
		return 0, false
	}
	n, ok := mcpproof.ParseKeyVersion(resp.Header.Get(mcpproof.KeyVersionHeader))
	return n, ok && n > used
}
