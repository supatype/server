package studioauth

import (
	"errors"
	"maps"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/studioctx"
	"github.com/supatype/server/internal/tokenaud"
)

// MintAppMCPUserToken is the token the gateway sends PostgREST for one app MCP data call: the end
// user's own verified claims with the user audience in place of the MCP resource, valid for at most a
// minute and never past the caller's own expiry, signed with the project's JWT secret. It carries no
// Studio claim and no scope, so PostgREST runs the call as that user under the app's own rules, which
// is the acting mode `self`. It never leaves the gateway. The caller's audience is always replaced, so a token that also named the user audience cannot carry the MCP resource upstream.
//
// Any claim in the reserved `supatype_` namespace the caller's token carried is dropped, as
// mintStudioToken does, and `scope` is dropped because it describes the MCP grant and means nothing
// to the data API.
func MintAppMCPUserToken(secret, wantAud string, caller jwt.MapClaims, now time.Time) (string, error) {
	claims, err := AppMCPUserClaims(wantAud, caller, now)
	if err != nil {
		return "", err
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}

// AppMCPUserClaims is what MintAppMCPUserToken signs. The transaction path sets the same map as the
// database session's request.jwt.claims, so the two cannot differ.
func AppMCPUserClaims(wantAud string, caller jwt.MapClaims, now time.Time) (jwt.MapClaims, error) {
	if len(caller) == 0 {
		return nil, errNoCallerClaims
	}
	if role, _ := caller["role"].(string); role != AppMCPRole {
		return nil, ErrAppMCPRole
	}
	claims := maps.Clone(caller)
	claims["aud"] = tokenaud.Want(wantAud)
	for name := range claims {
		if studioctx.IsReservedClaim(name) {
			delete(claims, name)
		}
	}
	delete(claims, "scope")
	claims["iat"] = now.Unix()
	claims["exp"] = studioTokenExpiry(caller, now).Unix()
	return claims, nil
}

// AppMCPToolClaim names the tool a function's token was minted for. It is in the reserved `supatype_`
// namespace, so every other issuer drops it or refuses it: MintAppMCPUserToken and mintStudioToken scrub
// it from a caller's claims, the sign-in server refuses a custom access token hook that sets it, and the
// data plane lets it through as an inert claim (studioctx.ToolClaim), so a function can call the data API as the
// user with the token it was given. Only MintAppMCPToolToken puts
// it in a token.
const AppMCPToolClaim = studioctx.ToolClaim

// AppMCPScopesClaim carries the MCP scopes the caller's grant holds, as a list, in a function's token.
const AppMCPScopesClaim = "scopes"

// MintAppMCPToolToken is MintAppMCPUserToken for a function tool call: the same user claims, plus the name of
// the tool and the caller's MCP scopes. The generated tool wrapper refuses a call whose token lacks the tool
// claim or names another tool, so a function is only reached through the gateway route that judged the
// call, and not by a session token sent straight to /functions/v1/<name>. The scopes replace any claim of
// that name the caller's token carried, and the tool claim is added after the reserved-namespace scrub, so
// neither can come from the caller.
func MintAppMCPToolToken(secret, wantAud string, caller jwt.MapClaims, tool string, scopes []string, now time.Time) (string, error) {
	claims, err := AppMCPUserClaims(wantAud, caller, now)
	if err != nil {
		return "", err
	}
	claims[AppMCPToolClaim] = tool
	claims[AppMCPScopesClaim] = append([]string{}, scopes...)
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}

// AppMCPRole is the one database role an app MCP call runs as: the end user's own. anon is never
// valid here, since a call is made for a signed-in user, and a service or admin role must never be
// reachable through a token a client holds.
const AppMCPRole = "authenticated"

// ErrAppMCPRole is a caller whose role is not AppMCPRole.
var ErrAppMCPRole = errors.New("studioauth: an app MCP call must run as the authenticated role")
