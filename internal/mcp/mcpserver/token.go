package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// clockSkew is how far a token's times may be off from this service's clock.
const clockSkew = 30 * time.Second

// Identity is who a token says is calling, and which project the request
// claims. The project's gateway has to confirm both before it counts.
type Identity struct {
	Project
	Sub      string
	ClientID string
	// Token is the bearer token as received, forwarded to the project's gateway.
	Token string
	// TenantHeaders are the Kong tenant headers the request carried, forwarded
	// with every call to the gateway.
	TenantHeaders http.Header
	// Surface is the MCP the request is for, so a verified answer is never reused across surfaces.
	// Empty is the Studio MCP.
	Surface Surface
	// Expires is the token's exp. Nothing about the caller is cached past it.
	Expires time.Time
	// ClientIP is the address of the client that made the request, as the proxy in front saw it. Empty
	// when unknown.
	ClientIP string
}

// AccessClaims are the parts of a supatype-auth access token this service reads.
type AccessClaims struct {
	jwt.RegisteredClaims
	ClientID string `json:"client_id,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

// identityExtra is the key under which an Identity travels in TokenInfo.
const identityExtra = "identity"

// claimsVerifier is the bearer check for one project. It reads the token's
// claims without checking the signature, which is the gateway's job, and
// refuses a token that was not issued for this project's MCP resource by this
// project's auth (RFC 8707), or has expired. It makes no call and reads nothing
// of the project's, so it is safe to run on a project claim nobody has
// verified yet.
//
// A refusal wraps auth.ErrInvalidToken, which the SDK answers with 401 and the
// metadata challenge. Expiry is checked here, not left to the gateway, because
// the gateway refuses an expired token with 403 and a client only refreshes on
// 401.
func claimsVerifier(p Project, now func() time.Time) auth.TokenVerifier {
	return func(_ context.Context, raw string, req *http.Request) (*auth.TokenInfo, error) {
		claims, err := checkClaims(raw, p, now())
		if err != nil {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		id := Identity{
			Project: p, Sub: claims.Subject, ClientID: claims.ClientID,
			Token: raw, TenantHeaders: tenantHeadersFor(p, req), Expires: claims.ExpiresAt.Time,
		}
		return &auth.TokenInfo{
			Expiration: claims.ExpiresAt.Time,
			UserID:     claims.Subject,
			Extra:      map[string]any{identityExtra: id},
		}, nil
	}
}

func checkClaims(raw string, p Project, now time.Time) (*AccessClaims, error) {
	return CheckAccessClaims(raw, p.Resource(), p.Issuer, now)
}

// CheckAccessClaims reads a token's claims without checking its signature and refuses a token that
// was not issued for exactly this resource by exactly this issuer, has no expiry or has expired
// (within the clock skew), or names nobody. The signature is the verifying service's job.
func CheckAccessClaims(raw, resource, issuer string, now time.Time) (*AccessClaims, error) {
	claims := &AccessClaims{}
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
	return claims, nil
}

// identityFrom recovers the Identity the bearer check attached to a request.
func identityFrom(ctx context.Context) (Identity, bool) {
	info := auth.TokenInfoFromContext(ctx)
	if info == nil {
		return Identity{}, false
	}
	id, ok := info.Extra[identityExtra].(Identity)
	return id, ok
}
