package appmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// originsPath is the gateway route that lists the origins the project's app resources are served on
// (its verified custom domains). It takes the proof over an empty token, so it works before the
// request has a token, which the first 401 challenge and the metadata document need.
const originsPath = "/app-mcp/origins"

// originsTTL is how long a project's origins are remembered. A newly verified custom domain is served
// once this has passed, and a removed one stops being named as soon after.
const originsTTL = 30 * time.Second

const originsLimit = 1024

type originsKey struct {
	tenant  mcpserver.Tenant
	gateway string
}

// OriginsSource returns a mcpserver.HeaderTenancy.RequestHosts that asks the project's gateway for its
// app origins and keeps the answer per project for originsTTL. Only an answer is kept: a refusal or a
// failure is not, so a forged tenant header cannot hold back the real project's list, and the request
// is then judged as arriving on the platform origin, which is the safe reading.
func OriginsSource(up mcpserver.Upstream, clock func() time.Time) func(*http.Request, mcpserver.Tenant, string) string {
	cache := mcpserver.NewTTLCache[originsKey, string](originsLimit, clock)
	return func(r *http.Request, tenant mcpserver.Tenant, gateway string) string {
		key := originsKey{tenant: tenant, gateway: gateway}
		if hosts, ok := cache.Get(key); ok {
			return hosts
		}
		hosts, ok := askOrigins(r.Context(), up, gateway, mcpserver.TenantHeadersOf(r))
		if !ok {
			return ""
		}
		cache.Put(key, hosts, cache.Now().Add(originsTTL))
		return hosts
	}
}

func askOrigins(ctx context.Context, up mcpserver.Upstream, gateway string, headers http.Header) (string, bool) {
	resp, err := up.Do(ctx, mcpserver.UpstreamRequest{
		Gateway: gateway, TenantHeaders: headers, Method: http.MethodGet, Path: originsPath, ProveWithoutToken: true,
	})
	if err != nil || resp.Status != http.StatusOK {
		return "", false
	}
	var answer struct {
		Origins []string `json:"origins"`
	}
	if json.Unmarshal(resp.Body, &answer) != nil {
		return "", false
	}
	return mcpserver.JoinHosts(answer.Origins...), true
}
