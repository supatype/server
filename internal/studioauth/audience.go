package studioauth

import (
	"maps"
	"net/http"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/tokenaud"
)

// callerAudienceAccepted reports whether a verified token may act in Studio: it names the user
// audience, or none, or the gateway checked an MCP proof for exactly this bearer
// (gateway/audience_guard.go). A token issued for the project MCP is otherwise refused here.
func callerAudienceAccepted(req *http.Request, claims jwt.MapClaims, want string) bool {
	return tokenaud.AcceptsClaims(claims, tokenaud.Want(want)) ||
		mcpproof.Verified(req.Context(), extractBearerToken(req))
}

// claimsForUpstream is the caller's claims for the token the gateway mints to act as Studio. A
// caller whose token named another audience (an MCP call the gateway admitted) gets the user
// audience instead, so PostgREST, which accepts only that one, runs the request. The caller's own
// claims are never changed.
func claimsForUpstream(claims jwt.MapClaims, want string) jwt.MapClaims {
	want = tokenaud.Want(want)
	if tokenaud.AcceptsClaims(claims, want) {
		return claims
	}
	out := maps.Clone(claims)
	out["aud"] = want
	return out
}
