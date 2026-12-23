package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/origins"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/utilities"
)

// The app MCP's own gateway routes (Phase-15.6-App-MCP-Contract section 4). Verify and models are judged
// by the audience guard, which admits an app-resource token only with the MCP's proof. The key
// exchange takes no bearer, so it checks the proof itself.

// keyTokenLifetime is how long a token exchanged from an API key lives. Revoking the key stops new
// exchanges, and the ones already made die within this.
const keyTokenLifetime = 300 * time.Second

// maxKeyRequest bounds the exchange body: a key is about fifty characters.
const maxKeyRequest = 8 << 10

// maxKeyLength bounds a key before it is hashed and looked up.
const maxKeyLength = 128

func (d *Deps) appMCP() *appMCP {
	if d.AppMCP == nil {
		d.AppMCP = newAppMCP(d)
	}
	return d.AppMCP
}

func buildAppMCPVerify(d *Deps) http.Handler { return d.appMCP().callerHandler(respondVerify) }
func buildAppMCPModels(d *Deps) http.Handler { return d.appMCP().callerHandler(respondModels) }
func buildAppMCPKey(d *Deps) http.Handler    { return http.HandlerFunc(d.appMCP().exchangeKey) }

// callerHandler is a route that answers for a verified app token. The audience guard has already
// checked the proof for this bearer and recorded it; a token that did not pass through it, a user
// token for one, is not admitted.
func (a *appMCP) callerHandler(respond func(http.ResponseWriter, *appMCP, appCaller, *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, on := a.app(r); !on {
			writeAppOff(w)
			return
		}
		bearer := bearerToken(r)
		if bearer == "" || !mcpproof.Verified(r.Context(), bearer) {
			writeAppRefusal(w, unauthorized("The app MCP's proof is required"))
			return
		}
		caller, ref := a.authenticate(r, bearer)
		if ref != nil {
			writeAppRefusal(w, ref)
			return
		}
		respond(w, a, caller, r)
	})
}

func respondVerify(w http.ResponseWriter, _ *appMCP, c appCaller, _ *http.Request) {
	utilities.WriteJSON(w, http.StatusOK, map[string]any{
		"sub": c.sub, "email": c.email, "client_id": c.clientID, "scopes": c.scopes, "exp": c.exp.Unix(),
	})
}

func respondModels(w http.ResponseWriter, a *appMCP, _ appCaller, r *http.Request) {
	app, _ := a.app(r)
	answer := app.ModelsAnswer(a.writes().Available() == nil)
	if models, ok := answer["models"].([]proxy.AppMCPModel); ok {
		models = withBulkOnlyWhereItRuns(models, a.writes().Available() == nil)
		if a.adminConfig != nil {
			models = proxy.WithFieldShapes(models, a.adminConfig(r.Context()))
		}
		answer["models"] = models
	}
	utilities.WriteJSON(w, http.StatusOK, answer)
}

// keyRequest is the body of POST /app-mcp/auth/key.
type keyRequest struct {
	Key string `json:"key"`
	// Resource is the app resource the token is for, named by the MCP, which knows the host the client
	// used. Absent, it is the project's platform origin.
	Resource string `json:"resource"`
}

// exchangeKey turns a per-user API key into a short-lived app-resource token. The raw key goes no
// further than this function: it is hashed here and only the hash is looked up.
func (a *appMCP) exchangeKey(w http.ResponseWriter, r *http.Request) {
	if !a.proofValid(r) {
		a.refuseProof(w, r)
		return
	}
	if !a.keyLimit.allow(keyClient(r), a.now()) {
		w.Header().Set("Retry-After", "3")
		utilities.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	if _, on := a.app(r); !on {
		writeAppOff(w)
		return
	}
	if a.keys == nil {
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "keys_unavailable"})
		return
	}
	req, ref := readKeyRequest(r)
	if ref != nil {
		writeAppRefusal(w, ref)
		return
	}
	resource, ok := a.resourceFor(req.Resource)
	if !ok {
		writeAppRefusal(w, &appRefusal{status: http.StatusBadRequest, code: "invalid_resource"})
		return
	}
	key, ref := a.useKey(r, req.Key)
	if ref != nil {
		writeAppRefusal(w, ref)
		return
	}
	token, err := a.mintKeyToken(key, resource)
	if err != nil {
		writeMintFailure(w, err)
		return
	}
	utilities.WriteJSON(w, http.StatusOK, map[string]any{"access_token": token, "expires_in": int(keyTokenLifetime.Seconds())})
}

func readKeyRequest(r *http.Request) (keyRequest, *appRefusal) {
	var req keyRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxKeyRequest))
	if err != nil || json.Unmarshal(body, &req) != nil || req.Key == "" {
		return req, &appRefusal{status: http.StatusBadRequest, code: "invalid_request"}
	}
	return req, nil
}

// useKey looks the key up by its hash. A string that is not shaped like a key is refused without a
// lookup, and an unknown key and a revoked one get the same answer.
func (a *appMCP) useKey(r *http.Request, raw string) (MCPKey, *appRefusal) {
	invalid := &appRefusal{status: http.StatusUnauthorized, code: "invalid_key"}
	if !strings.HasPrefix(raw, mcpKeyPrefix) || len(raw) > maxKeyLength {
		return MCPKey{}, invalid
	}
	key, err := a.keys.UseKey(r.Context(), hashMCPKey(raw), a.now())
	switch {
	case errors.Is(err, ErrMCPKeyNotFound):
		return MCPKey{}, invalid
	case err != nil:
		return MCPKey{}, &appRefusal{status: http.StatusServiceUnavailable, code: "keys_unavailable"}
	case key.RevokedAt != nil:
		return MCPKey{}, invalid
	}
	return key, nil
}

// resourceFor is the audience a key token is issued for: the one the MCP named, if it is an app MCP
// address, else the project's platform origin.
func (a *appMCP) resourceFor(named string) (string, bool) {
	if named != "" {
		resource, ok := origins.Resource(named)
		return resource, ok && isAppResource(resource) && origins.Has(a.origins, resource)
	}
	origin, ok := strings.CutSuffix(a.issuer, "/auth/v1")
	if !ok || origin == "" {
		return "", false
	}
	return origin + "/mcp/v1", true
}

// isAppResource reports whether s is an app MCP address: https (http only for a local host, as
// self-host development runs), host and path `/mcp/v1`, and nothing else.
func isAppResource(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/mcp/v1" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
	}
	return false
}

// mintKeyToken is shaped like the OAuth token for the app resource: the audience, the scopes the key
// holds, `api-key:<id>` for client_id, and no session_id.
func (a *appMCP) mintKeyToken(key MCPKey, resource string) (string, error) {
	now := a.now()
	role := key.Role
	if role == "" {
		role = studioauth.AppMCPRole
	}
	if role != studioauth.AppMCPRole {
		return "", studioauth.ErrAppMCPRole
	}
	claims := jwt.MapClaims{
		"sub": key.UserID, "role": role, "aud": []string{resource}, "scope": strings.Join(scopesOfKey(key), " "),
		"client_id": apiKeyClientPrefix + key.ID, "iat": now.Unix(), "exp": now.Add(keyTokenLifetime).Unix(),
	}
	if a.issuer != "" {
		claims["iss"] = a.issuer
	}
	if key.Email != "" {
		claims["email"] = key.Email
	}
	if key.AppMetadata != nil {
		claims["app_metadata"] = key.AppMetadata
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(a.secret))
}

// scopesOfKey is the app MCP scopes a key holds: any it names that are not ours are dropped, and a key
// with none is a read key.
func scopesOfKey(key MCPKey) []string {
	return scopesOf(jwt.MapClaims{"scope": strings.Join(key.Scopes, " ")})
}

func buildAppMCPOrigins(d *Deps) http.Handler { return http.HandlerFunc(d.appMCP().listOrigins) }

// listOrigins answers GET /app-mcp/origins: the origins of the project's allowed app resources
// (the platform host's is not repeated), so the MCP can tell which host a request arrived on is the
// project's own before any token exists. It takes no bearer, so it checks the proof itself, over an
// empty token. It answers whether or not the app MCP is on: the origins say nothing about the app. The
// app's own name rides along while it is on, for the MCP's public metadata, which has no token to read
// /app-mcp/models with.
func (a *appMCP) listOrigins(w http.ResponseWriter, r *http.Request) {
	if !a.proofValid(r) {
		a.refuseProof(w, r)
		return
	}
	answer := map[string]any{"origins": a.appOrigins}
	if app, on := a.app(r); on && app.Name != "" {
		answer["name"] = app.Name
	}
	utilities.WriteJSON(w, http.StatusOK, answer)
}

// appOriginsOf is the normalised, distinct origins of the app resources (path /mcp/v1) in resources.
func appOriginsOf(resources []string, platform string) []string {
	out := []string{}
	seen := map[string]struct{}{platform: {}}
	for _, raw := range resources {
		resource, ok := origins.Resource(raw)
		if !ok || !isAppResource(resource) {
			continue
		}
		origin, _ := origins.Origin(resource)
		if _, dup := seen[origin]; dup {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out
}
