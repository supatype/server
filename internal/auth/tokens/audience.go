package tokens

import "github.com/golang-jwt/jwt/v5"

// AccessTokenAudience builds the aud claim of an access token.
//
// With no resource the claim is the single user audience, serialised as a string, exactly as before.
//
// A session authorised for an RFC 8707 resource gets that resource alone. The user audience is left
// out on purpose: the gateway, the auth API and PostgREST accept only tokens that name the user
// audience, so a token issued for the project's MCP works at the MCP and nowhere else
// (Decision-MCP-Token-Passthrough-2026-11-28, step zero). A refresh of that session reads the same
// session resource, so it stays narrow.
func AccessTokenAudience(userAud string, resource *string) jwt.ClaimStrings {
	if !NamesResource(userAud, resource) {
		return jwt.ClaimStrings{userAud}
	}
	return jwt.ClaimStrings{*resource}
}

// NamesResource reports whether resource names a real RFC 8707 resource: it is set, not empty, and not
// the user audience. A resource equal to the user audience names no resource, because a token for it
// is a user token. The access token audience, the issuance guard and the authorize check all use this
// one rule.
func NamesResource(userAud string, resource *string) bool {
	return resource != nil && *resource != "" && *resource != userAud
}
