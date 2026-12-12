package platformmcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// The scopes the platform MCP names in its metadata and in its 401. They are the ones a client is
// told to ask for, so a client that asks for exactly what is listed is never refused.
const (
	ScopeRead   = "mcp:read"
	ScopeWrite  = "mcp:write"
	ScopeDeploy = "mcp:deploy"
)

// Scopes is the scope list of the metadata and the challenge.
func Scopes() []string { return []string{ScopeRead, ScopeWrite, ScopeDeploy} }

// identity is who the pre-check says is calling. Until the control plane answers, it is only what
// the token claims: nothing about it is verified here. Sub is empty for an opaque token, which
// carries no claims the MCP can read. Key is a hash of the raw token, never of a claim, so a forged
// token can only use up its own in-flight slots. state belongs to this one request.
type identity struct {
	Sub      string
	ClientID string
	Token    string
	Key      string
	// MayWrite is whether the tools that change data are listed to this caller: the token's scope names
	// mcp:write, or it is an opaque token whose scope the MCP cannot read. It only decides what is listed.
	// The control plane judges every call from the verified grant.
	MayWrite bool
	// MayDeploy is whether the tools that change schema and code are listed to this caller: the token's
	// scope names mcp:deploy beside mcp:write. An opaque token never has it, as the control plane never
	// lets an access token deploy. It only decides what is listed, and (once the control plane has accepted
	// the token, see confirmedTokens) the request size limit; the control plane judges every call.
	MayDeploy bool
	state     *callState
}

// opaqueToken is the shape of an access token Cloud issues as an opaque string: spt_ and 40 hex
// characters. It mirrors isAccessTokenFormat in the control plane.
var opaqueToken = regexp.MustCompile("^spt_[0-9a-f]{40}$")

// tokenKey is the in-flight limiter key of a bearer: the hex sha256 of the raw token.
func tokenKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

const identityExtra = "identity"

// claimsVerifier is the bearer check. It reads the token's claims without checking the signature,
// which is the control plane's job on every call, and refuses a token that was not issued for this
// resource by this issuer, has expired, names nobody, or carries neither MCP scope. An opaque spt_
// token has no claims to read, so it skips that check and is forwarded for the control plane to
// decide. It makes no call, so a refusal costs nothing upstream. A refusal wraps
// auth.ErrInvalidToken, which the SDK answers with 401 and the metadata challenge.
func claimsVerifier(resource, issuer string, now func() time.Time) auth.TokenVerifier {
	return func(_ context.Context, raw string, _ *http.Request) (*auth.TokenInfo, error) {
		id := identity{Token: raw, Key: tokenKey(raw), state: &callState{}}
		if opaqueToken.MatchString(raw) {
			id.MayWrite = true
			return &auth.TokenInfo{Extra: map[string]any{identityExtra: id}}, nil
		}
		claims, err := mcpserver.CheckAccessClaims(raw, resource, issuer, now())
		if err == nil && !hasMCPScope(claims.Scope) {
			err = errors.New("token carries neither mcp:read nor mcp:write")
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		id.Sub, id.ClientID = claims.Subject, claims.ClientID
		scopes := strings.Fields(claims.Scope)
		id.MayWrite = slices.Contains(scopes, ScopeWrite)
		id.MayDeploy = id.MayWrite && slices.Contains(scopes, ScopeDeploy)
		return &auth.TokenInfo{
			Expiration: claims.ExpiresAt.Time,
			UserID:     claims.Subject,
			Scopes:     strings.Fields(claims.Scope),
			Extra:      map[string]any{identityExtra: id},
		}, nil
	}
}

func hasMCPScope(scope string) bool {
	for _, s := range strings.Fields(scope) {
		if s == ScopeRead || s == ScopeWrite {
			return true
		}
	}
	return false
}

// identityFrom recovers the identity the bearer check attached to a request.
func identityFrom(ctx context.Context) (identity, bool) {
	return identityOf(auth.TokenInfoFromContext(ctx))
}

// identityOf reads the identity out of the token info a request carries.
func identityOf(info *auth.TokenInfo) (identity, bool) {
	if info == nil {
		return identity{}, false
	}
	id, ok := info.Extra[identityExtra].(identity)
	return id, ok
}
