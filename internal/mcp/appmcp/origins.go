package appmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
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
		answer, ok := askOrigins(r.Context(), up, gateway, mcpserver.TenantHeadersOf(r))
		if !ok {
			return ""
		}
		hosts := mcpserver.JoinHosts(answer.Origins...)
		cache.Put(key, hosts, cache.Now().Add(originsTTL))
		return hosts
	}
}

// originsAnswer is the part of the gateway's /app-mcp/origins answer this service reads. Name is the
// app's own name (mcp_app.name), present only while the app MCP is on and the app named itself.
// SignInOnOrigin is whether the project's auth server answers as an issuer on each origin, which one
// from before custom domains had their own sign-in address does not say.
type originsAnswer struct {
	Origins        []string `json:"origins"`
	Name           string   `json:"name"`
	SignInOnOrigin bool     `json:"signin_on_origin"`
}

func askOrigins(ctx context.Context, up mcpserver.Upstream, gateway string, headers http.Header) (originsAnswer, bool) {
	resp, err := up.Do(ctx, mcpserver.UpstreamRequest{
		Gateway: gateway, TenantHeaders: headers, Method: http.MethodGet, Path: originsPath, ProveWithoutToken: true,
	})
	if err != nil || resp.Status != http.StatusOK {
		return originsAnswer{}, false
	}
	var answer originsAnswer
	if json.Unmarshal(resp.Body, &answer) != nil {
		return originsAnswer{}, false
	}
	return answer, true
}

// resourceNameFallback names the resource when the app has not named itself or the gateway cannot say.
const resourceNameFallback = "Supatype app MCP"

type aboutKey struct {
	tenant  mcpserver.Tenant
	gateway string
}

// about is what the metadata document says of a project beyond its addresses.
type about struct {
	name           string
	signInOnOrigin bool
}

// aboutSource is that for the metadata document, which has no token and so cannot read
// /app-mcp/models. It comes from the same unauthenticated gateway answer as the origins and is kept per
// project for originsTTL. Only an answer is kept, so a failure is retried on the next request, and a
// failure never delays or fails the document: the fallback name and the project's own issuer are used.
type aboutSource struct {
	up    mcpserver.Upstream
	cache *mcpserver.TTLCache[aboutKey, about]
}

func newAboutSource(up mcpserver.Upstream, clock func() time.Time) *aboutSource {
	return &aboutSource{up: up, cache: mcpserver.NewTTLCache[aboutKey, about](originsLimit, clock)}
}

func (n *aboutSource) of(r *http.Request, p mcpserver.Project) about {
	key := aboutKey{tenant: p.Tenant, gateway: p.Gateway}
	if known, ok := n.cache.Get(key); ok {
		return known
	}
	answer, ok := askOrigins(r.Context(), n.up, p.Gateway, mcpserver.TenantHeadersFor(p, r))
	if !ok {
		return about{name: resourceNameFallback}
	}
	known := about{name: nameOrFallback(strings.TrimSpace(answer.Name)), signInOnOrigin: answer.SignInOnOrigin}
	n.cache.Put(key, known, n.cache.Now().Add(originsTTL))
	return known
}

func nameOrFallback(name string) string {
	if name == "" {
		return resourceNameFallback
	}
	return name
}
