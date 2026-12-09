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

// DerivedGatewayKeys derives each tenant's key from the master (Supatype Cloud), so this service
// holds one value and each tenant gateway only its own key.
type DerivedGatewayKeys struct{ Master []byte }

// KeyFor derives the tenant's key. A call with no tenant gets no key.
func (k DerivedGatewayKeys) KeyFor(tenant string) string {
	if tenant == "" {
		return ""
	}
	return mcpproof.TenantKey(k.Master, tenant)
}

// proveGatewayRequest adds the proof for hreq, built from what goes on the wire: the method, the
// request target as sent, the tenant header, the bearer token and the body bytes.
func proveGatewayRequest(hreq *http.Request, keys GatewayKeys, token string, body []byte, withoutToken bool, now time.Time) {
	if keys == nil || (token == "" && !withoutToken) {
		return
	}
	tenant := hreq.Header.Get(modes.TenantHeader)
	key := keys.KeyFor(tenant)
	if key == "" {
		return
	}
	call := mcpproof.Call{Method: hreq.Method, Target: hreq.URL.RequestURI(), Tenant: tenant, Token: token, Body: body}
	hreq.Header.Set(mcpproof.Header, mcpproof.Sign(key, call, now))
}
