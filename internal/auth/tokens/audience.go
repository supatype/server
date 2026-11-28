package tokens

import "github.com/golang-jwt/jwt/v5"

// AccessTokenAudience builds the aud claim of an access token.
//
// The user's own audience always comes first. Code that reads the claim with aud[0] (the request
// audience checks in internal/auth) keeps working, and the token stays valid for the gateway and
// PostgREST, which expect it.
//
// A session authorised for an RFC 8707 resource adds that resource after it, so a resource server
// that checks aud for its own URL accepts the token. With no resource the claim is the single user
// audience, serialised as a string, exactly as before.
func AccessTokenAudience(userAud string, resource *string) jwt.ClaimStrings {
	if resource == nil || *resource == "" || *resource == userAud {
		return jwt.ClaimStrings{userAud}
	}
	return jwt.ClaimStrings{userAud, *resource}
}
