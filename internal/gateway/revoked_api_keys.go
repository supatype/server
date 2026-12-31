package gateway

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/supatype/server/internal/utilities"
)

// withRevokedAPIKeys refuses a request that presents a bearer or apikey token whose api_key_id
// claim is in the tenant's revoked list. It reads the claim without verifying the signature:
// upstream PostgREST and auth verify the token. A revoked token is refused before they see it.
func withRevokedAPIKeys(d *Deps) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if d != nil && d.ManifestFor != nil {
				manifest := d.ManifestFor(r)
				if manifest != nil && len(manifest.RevokedAPIKeyIDs) > 0 && requestHasRevokedKey(r, manifest.RevokedAPIKeyIDs) {
					w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
					utilities.WriteJSON(w, http.StatusUnauthorized, map[string]string{"message": "Invalid API key"})
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requestHasRevokedKey reports whether any bearer or apikey token on r carries a revoked id.
func requestHasRevokedKey(r *http.Request, revoked []string) bool {
	for _, token := range requestTokens(r) {
		id := apiKeyIDFromToken(token)
		if id != "" && slices.Contains(revoked, id) {
			return true
		}
	}
	return false
}

// requestTokens returns the JWT-shaped credentials a client may present.
func requestTokens(r *http.Request) []string {
	var tokens []string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if token := strings.TrimSpace(auth[7:]); token != "" {
			tokens = append(tokens, token)
		}
	}
	if key := strings.TrimSpace(r.Header.Get("apikey")); key != "" {
		tokens = append(tokens, key)
	}
	return tokens
}

// apiKeyIDFromToken reads the api_key_id claim from a JWT payload, or "" when it has none.
func apiKeyIDFromToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		APIKeyID string `json:"api_key_id"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.APIKeyID
}
