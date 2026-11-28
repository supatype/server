package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/studioctx"
	"github.com/supatype/server/internal/tokenaud"
)

// The audience guard (Decision-MCP-Token-Passthrough-2026-11-28, option A).
//
// A token issued for the project MCP names only the MCP resource. It is accepted on the gateway
// routes the MCP calls, and only when the call carries a proof made with this project's MCP gateway
// key (internal/mcpproof), which only the MCP holds. Everywhere else, and without the proof, it is
// refused before any route sees it, so holding an MCP token gives no way around the MCP's tools,
// limits and audit. A token naming the project's user audience, or none, passes untouched, and so
// does a token the project did not sign.
//
// It sits in front of the router and not inside it. The Studio proxy forwards in process to the
// router itself, with a token it minted, so the guard judges the caller's own request once.

// mcpProxyPrefix is where the MCP's data calls go (mcpserver/data_gateway.go).
const mcpProxyPrefix = "/studio/proxy/rest/v1/"

// isMCPRoute reports whether method and path are a call the project MCP makes: verify.go,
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

// audienceGuard is the guard for cfg.
func audienceGuard(cfg *config.Config) Middleware {
	g := tokenGuard{want: tokenaud.Want(cfg.JWTAud), secret: cfg.JWTSecret, mcpKey: cfg.MCPGatewayKey.Reveal(), now: time.Now}
	return g.middleware
}

// tokenGuard judges the project tokens a request carries.
type tokenGuard struct {
	want   string
	secret string
	mcpKey string
	now    func() time.Time
}

func (g tokenGuard) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.carriesForeignToken(r, "") {
			next.ServeHTTP(w, r)
			return
		}
		if bearer, ok := g.provenMCPCall(r); ok {
			next.ServeHTTP(w, r.WithContext(mcpproof.WithVerified(r.Context(), bearer)))
			return
		}
		refuseAudience(w)
	})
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

// provenMCPCall reports whether r is an MCP route carrying its foreign token as the bearer, and
// nowhere else, with a valid proof for exactly this call. It returns that bearer.
func (g tokenGuard) provenMCPCall(r *http.Request) (string, bool) {
	bearer := bearerToken(r)
	if bearer == "" || !isMCPRoute(r.Method, r.URL.Path) || g.carriesForeignToken(r, bearer) {
		return "", false
	}
	call := mcpproof.Call{
		Method: r.Method, Target: r.URL.RequestURI(), Tenant: r.Header.Get(modes.TenantHeader), Token: bearer,
	}
	return bearer, mcpproof.Verify(g.mcpKey, r.Header.Get(mcpproof.Header), call, g.now())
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
