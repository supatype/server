package gateway

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/origins"
	"github.com/supatype/server/internal/studioctx"
	"github.com/supatype/server/internal/tokenaud"
)

// The audience guard (Decision-MCP-Token-Passthrough-2026-11-28, option A).
//
// A token issued for an MCP resource names only that resource. It is accepted on the gateway routes
// that MCP calls, and only when the call carries a proof made with this project's MCP gateway key
// (internal/mcpproof), which only the MCP holds. Everywhere else, and without the proof, it is
// refused before any route sees it, so holding an MCP token gives no way around the MCP's tools,
// limits and audit. A token naming the project's user audience, or none, passes untouched, and so
// does a token the project did not sign.
//
// There are two MCP surfaces, the Studio MCP and the app MCP, and each has its own resource and its
// own routes. A token proven for one is refused on the other's routes.
//
// It sits in front of the router and not inside it. The Studio proxy forwards in process to the
// router itself, with a token it minted, so the guard judges the caller's own request once.

// mcpProxyPrefix is where the Studio MCP's data calls go (mcpserver/data_gateway.go).
const mcpProxyPrefix = "/studio/proxy/rest/v1/"

// mcpResource is the MCP surface a token was issued for. The project's address for a surface is its
// resource (RFC 8707): the Studio MCP's `<origin>/mcp` or the app MCP's `<origin>/mcp/v1`.
type mcpResource int

const (
	// resourceStudio is the Studio MCP. It is also how any other foreign audience is judged, which is how
	// every token was judged before the app MCP existed.
	resourceStudio mcpResource = iota
	resourceApp
	// resourceAmbiguous is a token naming both surfaces, which is admitted on neither.
	resourceAmbiguous
)

// mcpRoutes is the routes a token for each surface may reach.
var mcpRoutes = map[mcpResource]func(method, path string) bool{
	resourceStudio: isMCPRoute,
	resourceApp:    isAppMCPRoute,
}

// The paths that end each surface's resource.
const (
	appResourcePath    = "/mcp/v1"
	studioResourcePath = "/mcp"
)

// mcpResourceOf reads which surface token was issued for from its audience. The signature is not
// checked, so the answer is used only to refuse, or after the signature has been verified.
func mcpResourceOf(token string, own map[string]struct{}) mcpResource {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return resourceStudio
	}
	aud, _ := claims.GetAudience()
	var app, studio bool
	for _, a := range aud {
		u, err := url.Parse(a)
		if err != nil || u.Host == "" {
			continue
		}
		switch strings.TrimRight(u.Path, "/") {
		case appResourcePath:
			if !origins.Has(own, a) {
				// An app audience on a host that is not the project's is no resource of this project.
				return resourceAmbiguous
			}
			app = true
		case studioResourcePath:
			studio = true
		}
	}
	switch {
	case app && studio:
		return resourceAmbiguous
	case app:
		return resourceApp
	}
	return resourceStudio
}

// isMCPRoute reports whether method and path are a call the Studio MCP makes: verify.go,
// schema_gateway.go and data_gateway.go in internal/mcp/mcpserver.
func isMCPRoute(method, path string) bool {
	switch path {
	case "/studio/auth/verify", "/studio/models":
		return method == http.MethodGet
	case "/admin/preview-links":
		return method == http.MethodPost
	}
	return strings.HasPrefix(path, mcpProxyPrefix) && !strings.Contains(path, "..")
}

// isAppMCPRoute reports whether method and path are a call the app MCP makes: its gateway routes
// (a bulk or nested write names its table below /app-mcp/bulk/ or /app-mcp/nested/) and the data API. What may be done on the data API is judged per call (appMCP.serveData).
func isAppMCPRoute(method, path string) bool {
	switch path {
	case "/app-mcp/auth/verify", "/app-mcp/models":
		return method == http.MethodGet
	case "/app-mcp/auth/key":
		return method == http.MethodPost
	}
	if isAppToolPath(path) {
		return method == http.MethodPost
	}
	for _, prefix := range []string{appBulkPrefix, appNestedPrefix} {
		if table, ok := strings.CutPrefix(path, prefix); ok {
			return method == http.MethodPost && table != "" && !strings.ContainsAny(table, "/.\\")
		}
	}
	return isAppDataPath(path)
}

// appBulkPrefix is where a bulk write to one exposed table is posted.
const appBulkPrefix = "/app-mcp/bulk/"

// isAppDataPath is the data API: /rest/v1 and everything under it, with no dot segment.
func isAppDataPath(path string) bool {
	return (path == "/rest/v1" || strings.HasPrefix(path, "/rest/v1/")) && !strings.Contains(path, "..")
}

// audienceGuard is the guard for the deployment d describes.
func audienceGuard(d *Deps) Middleware {
	cfg := d.Config
	g := tokenGuard{
		want: tokenaud.Want(cfg.JWTAud), secret: cfg.JWTSecret, mcpKey: cfg.MCPGatewayKey.Reveal(), keyVersion: cfg.KeyVersion(), replay: mcpproof.NewReplayCache(0), now: time.Now,
		app: d.appMCP(),
	}
	return g.middleware
}

// tokenGuard judges the project tokens a request carries.
type tokenGuard struct {
	want   string
	secret string
	mcpKey string
	// keyVersion is the tenant key version this gateway holds. It is told to a caller whose proof
	// does not verify (refusedProof), so the shared MCP can derive the key for it.
	keyVersion int
	// replay refuses a second use of a proof; it is per process, so per gateway replica.
	replay *mcpproof.ReplayCache
	now    func() time.Time
	app    *appMCP
}

func (g tokenGuard) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The markers say a call came through the app MCP, so only the gateway may set them, on a call it
		// admitted (appMCP.forward). Whatever a caller sent is dropped before a hook or an upstream sees it.
		stripMCPMarkers(r.Header)
		if !g.carriesForeignToken(r, "") {
			r, relayProofBad := g.markRelayed(r)
			if g.refusesUnadmittedRelay(r) {
				if relayProofBad {
					g.tellKeyVersion(w, r)
				}
				refuseRelayMarker(w)
				return
			}
			dropProofUnlessConsumed(r)
			next.ServeHTTP(w, r)
			return
		}
		bearer, resource, verdict := g.judgeMCPCall(r)
		if verdict != callProven {
			if verdict == callProofBad {
				g.tellKeyVersion(w, r)
			}
			refuseAudience(w)
			return
		}
		r = r.WithContext(mcpproof.WithVerified(r.Context(), bearer))
		dropProofUnlessConsumed(r)
		if resource == resourceApp && isAppDataPath(r.URL.Path) {
			g.app.serveData(w, r, bearer, next)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// proofConsumers are the routes that take no bearer and so check the MCP's proof header themselves
// (appMCP.proofValid). The proof is dropped from every other request once the guard has judged it.
var proofConsumers = map[string]bool{"/app-mcp/auth/key": true, "/app-mcp/origins": true}

// dropProofUnlessConsumed removes the MCP's proof header from a request that has been judged, so a proof a
// client sent (it cannot forge a valid one, but it can send the header) never reaches a function, the
// storage service or any other upstream that has no use for it (review L1).
func dropProofUnlessConsumed(r *http.Request) {
	if !proofConsumers[r.URL.Path] {
		r.Header.Del(mcpproof.Header)
	}
}

// foreign reports whether token is one this project issued for another audience. Only the
// project's own tokens are judged: a JWT another service signed (a webhook's, an identity
// provider's), which a function or the app may take, passes untouched. With no secret to tell them
// apart, every foreign audience is refused.
func (g tokenGuard) foreign(token string) bool {
	return tokenaud.Foreign(token, g.want) && (g.secret == "" || tokenaud.SignedWith(token, g.secret))
}

// carriesForeignToken reports whether any value in r that could be a token, other than except, is
// a project token for another audience.
func (g tokenGuard) carriesForeignToken(r *http.Request, except string) bool {
	for _, token := range studioctx.PresentedTokens(r) {
		if token != "" && token != except && g.foreign(token) {
			return true
		}
	}
	return false
}

// provenMCPCall reports whether r is a route of the surface its foreign token was issued for, carrying
// that token as the bearer and nowhere else, with a valid proof for exactly this call. It returns that
// bearer and the surface.
func (g tokenGuard) provenMCPCall(r *http.Request) (string, mcpResource, bool) {
	bearer, resource, verdict := g.judgeMCPCall(r)
	if verdict != callProven {
		return "", 0, false
	}
	return bearer, resource, true
}

// callVerdict is how judgeMCPCall found a call.
type callVerdict int

const (
	// callNotMCP: not an MCP call at all (no bearer, a route of another surface, a token elsewhere).
	callNotMCP callVerdict = iota
	// callProofBad: shaped like an MCP call, and its proof did not verify.
	callProofBad
	callProven
)

// judgeMCPCall is provenMCPCall with the reason a call was refused: only a call that is shaped like an MCP
// call and then fails its proof is callProofBad, the one case a caller can mend by deriving another key.
func (g tokenGuard) judgeMCPCall(r *http.Request) (string, mcpResource, callVerdict) {
	bearer := bearerToken(r)
	if bearer == "" {
		return "", 0, callNotMCP
	}
	resource := mcpResourceOf(bearer, g.app.origins)
	routes, known := mcpRoutes[resource]
	if !known || !routes(r.Method, r.URL.Path) || g.carriesForeignToken(r, bearer) {
		return "", 0, callNotMCP
	}
	if !mcpproof.VerifyRequest(g.replay, g.mcpKey, r, r.Header.Get(modes.TenantHeader), bearer, g.now()) {
		return "", 0, callProofBad
	}
	return bearer, resource, callProven
}

// tellKeyVersion adds the key version header to a refusal of a call whose proof did not verify.
func (g tokenGuard) tellKeyVersion(w http.ResponseWriter, r *http.Request) {
	refusedProof(w, r, g.keyVersion)
}

// refusedProof says, on the refusal of a call whose MCP proof did not verify, which tenant key version this
// gateway holds, so the caller can derive that key and send the call once more. It says nothing to a call
// that carried no proof header: only the MCP sends one, and nobody else is owed the number.
func refusedProof(w http.ResponseWriter, r *http.Request, version int) {
	if r.Header.Get(mcpproof.Header) == "" {
		return
	}
	if version < 1 {
		version = 1
	}
	w.Header().Set(mcpproof.KeyVersionHeader, strconv.Itoa(version))
}

func bearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) <= 7 || !strings.EqualFold(auth[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

func refuseAudience(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "token_audience",
		"message": "This token was issued for another service and is not accepted here.",
	})
}

// isAppToolPath is /app-mcp/tools/<name>: one segment, with no dot segment or escape to resolve
// differently below.
func isAppToolPath(path string) bool {
	name, ok := strings.CutPrefix(path, "/app-mcp/tools/")
	return ok && name != "" && !strings.ContainsAny(name, "/%\\") && name != "." && name != ".."
}
