package studioauth

import (
	"net/http"
	"slices"
	"strings"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/jwtsecret"
)

// Result is the outcome of an admin access check.
type Result struct {
	Allowed bool
	Message string
	Role    string
	Sub     string
	// Permissions is set when capability came from a membership role. Nil on the
	// legacy claim path, where the claim only ever meant "is an admin".
	Permissions *StudioPermissions
	// Claims is the verified token's claim set, which a request acting as Studio
	// forwards with the Studio claim added (studio_token.go). Nil when the token
	// did not verify.
	Claims jwt.MapClaims
}

// VerifyBearerToken validates a user JWT and checks studio admin role membership.
// Role resolution: app_metadata.role first, then top-level role when it is an admin role.
func VerifyBearerToken(token string, secrets jwtsecret.Set, adminRoles []string) Result {
	token = strings.TrimSpace(token)
	if token == "" {
		return Result{Allowed: false, Message: msgAuthRequired}
	}
	if secrets.Empty() {
		return Result{Allowed: false, Message: "JWT secret not configured"}
	}

	claims := jwt.MapClaims{}
	err := secrets.Try(func(secret string) error {
		claims = jwt.MapClaims{}
		_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
			if t.Method != jwt.SigningMethodHS256 {
				return nil, jwt.ErrSignatureInvalid
			}
			return []byte(secret), nil
		})
		return err
	})
	if err != nil {
		return Result{Allowed: false, Message: msgInvalidToken}
	}

	sub, _ := claims["sub"].(string)
	if strings.TrimSpace(sub) == "" {
		return Result{Allowed: false, Message: msgNoSubject}
	}

	role, ok := resolveStudioAdminRole(claims, adminRoles)
	if !ok {
		return Result{
			Allowed: false,
			Message: "You don't have permission to access the admin panel",
			Sub:     sub,
			Role:    role,
			Claims:  claims,
		}
	}

	return Result{Allowed: true, Message: "ok", Role: role, Sub: sub, Claims: claims}
}

// VerifyRequest extracts Bearer token from req and verifies it.
func VerifyRequest(req *http.Request, secrets jwtsecret.Set, adminRoles []string) Result {
	return VerifyBearerToken(extractBearerToken(req), secrets, adminRoles)
}

func resolveStudioAdminRole(claims jwt.MapClaims, adminRoles []string) (string, bool) {
	if appMeta, ok := claims["app_metadata"].(map[string]interface{}); ok {
		if r, ok := appMeta["role"].(string); ok && r != "" {
			if slices.Contains(adminRoles, r) {
				return r, true
			}
		}
	}
	if r, ok := claims["role"].(string); ok && r != "" {
		if slices.Contains(adminRoles, r) {
			return r, true
		}
	}
	// Expose resolved non-admin role for error messages when present.
	if appMeta, ok := claims["app_metadata"].(map[string]interface{}); ok {
		if r, ok := appMeta["role"].(string); ok && r != "" {
			return r, false
		}
	}
	if r, ok := claims["role"].(string); ok && r != "" {
		return r, false
	}
	return "", false
}

func extractBearerToken(req *http.Request) string {
	auth := strings.TrimSpace(req.Header.Get("Authorization"))
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

// identityRefusal refuses a verified token that is still not good for Studio: one
// minted for another audience, or one whose session has ended. Signing out,
// revoking a session or deleting the user must cut access at once, and the token
// alone cannot say so: it stays valid until exp. Both are checked before the
// role, so they answer 401 rather than 403.
func identityRefusal(req *http.Request, c Config, res Result) *Result {
	if res.Claims == nil {
		return nil
	}
	if !callerAudienceAccepted(req, res.Claims, c.JWTAud) {
		return &Result{Allowed: false, Message: msgInvalidToken}
	}
	return sessionRefusal(req, c, res.Claims, res.Sub)
}

// ResolveAccess decides Studio access for a request.
//
// The token establishes *identity* (signature, expiry, subject). Capability comes
// from `_supatype.studio_members` when a lookup is configured, so a user with no
// membership row is refused even if their claims say "admin", and a member is
// admitted without needing any claim at all.
func ResolveAccess(req *http.Request, c Config) Result {
	res := VerifyRequest(req, c.verifySecrets(), c.adminRoles(req.Context()))
	if refusal := identityRefusal(req, c, res); refusal != nil {
		return *refusal
	}
	if refusal := relayModeRefusal(req, res); refusal != nil {
		return *refusal
	}
	if relayed, ok := relayedElevatedAccess(req, res); ok {
		return relayed
	}
	if c.StudioRole == nil {
		return res
	}

	// A token that failed verification outright carries no usable identity.
	if strings.TrimSpace(res.Sub) == "" {
		return res
	}

	role, ok := c.StudioRole(res.Sub)
	role = strings.TrimSpace(role)
	if !ok || role == "" {
		return Result{
			Allowed: false,
			Message: "You don't have permission to access the admin panel",
			Sub:     res.Sub,
		}
	}

	// A role this deployment does not understand grants nothing: see
	// capability.go for why unknown roles must not inherit.
	perms, known := PermissionsForRole(role)
	if !known {
		return Result{
			Allowed: false,
			Message: "Unrecognised Studio role \"" + role + "\": access denied",
			Role:    role,
			Sub:     res.Sub,
		}
	}

	return Result{Allowed: true, Message: "ok", Role: role, Sub: res.Sub, Permissions: &perms, Claims: res.Claims}
}
