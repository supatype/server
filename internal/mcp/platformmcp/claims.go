package platformmcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// The scopes the platform MCP names in its metadata and in its 401. They are the ones a client is
// told to ask for, so a client that asks for exactly what is listed is never refused.
const (
	ScopeRead  = "mcp:read"
	ScopeWrite = "mcp:write"
)

// Scopes is the scope list of the metadata and the challenge.
func Scopes() []string { return []string{ScopeRead, ScopeWrite} }

// clockSkew is how far a token's times may be off from this service's clock.
const clockSkew = 30 * time.Second

// accessClaims are the parts of a platform access token this service reads.
type accessClaims struct {
	jwt.RegisteredClaims
	ClientID string `json:"client_id,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

// identity is who the pre-check says is calling. Until the control plane answers, it is only what
// the token claims: nothing about it is verified here. Sub is empty for an opaque token, which
// carries no claims the MCP can read. Key is a hash of the raw token, never of a claim, so a forged
// token can only use up its own in-flight slots.
type identity struct {
	Sub      string
	ClientID string
	Token    string
	Key      string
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
// decide. It makes no call, so a refusal costs nothing upstream. A refusal wraps auth.ErrInvalidToken, which the SDK answers
// with 401 and the metadata challenge.
func claimsVerifier(resource, issuer string, now func() time.Time) auth.TokenVerifier {
	return func(_ context.Context, raw string, _ *http.Request) (*auth.TokenInfo, error) {
		if opaqueToken.MatchString(raw) {
			return &auth.TokenInfo{Extra: map[string]any{identityExtra: identity{Token: raw, Key: tokenKey(raw)}}}, nil
		}
		claims, err := checkClaims(raw, resource, issuer, now())
		if err != nil {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		return &auth.TokenInfo{
			Expiration: claims.ExpiresAt.Time,
			UserID:     claims.Subject,
			Scopes:     strings.Fields(claims.Scope),
			Extra:      map[string]any{identityExtra: identity{Sub: claims.Subject, ClientID: claims.ClientID, Token: raw, Key: tokenKey(raw)}},
		}, nil
	}
}

func checkClaims(raw, resource, issuer string, now time.Time) (*accessClaims, error) {
	claims := &accessClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return nil, err
	}
	v := jwt.NewValidator(
		jwt.WithAudience(resource),
		jwt.WithIssuer(issuer),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(clockSkew),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	if err := v.Validate(claims); err != nil {
		return nil, err
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return nil, errors.New("token has no subject")
	}
	if !hasMCPScope(claims.Scope) {
		return nil, errors.New("token carries neither mcp:read nor mcp:write")
	}
	return claims, nil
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
	info := auth.TokenInfoFromContext(ctx)
	if info == nil {
		return identity{}, false
	}
	id, ok := info.Extra[identityExtra].(identity)
	return id, ok
}
