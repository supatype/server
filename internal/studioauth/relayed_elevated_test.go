package studioauth

import (
	"context"
	"net/http"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
)

// elevatedRequest is a call carrying the control plane's token for an elevated call made for platform
// account "acct-1" with no linked project user: the sentinel role, the elevated mode claim and the project
// role "admin". header is the acting mode the call asks for; extra varies a claim; marked and admitted say
// whether the token carries the relay marker and whether the gateway admitted it as a proven relayed call.
func elevatedRequest(header string, marked, admitted bool, extra jwt.MapClaims) *http.Request {
	claims := jwt.MapClaims{
		"sub": "acct-1", "role": mcpproof.ElevatedRelayRole, "aud": "authenticated",
		mcpproof.ModeClaim: "elevated", mcpproof.RoleClaim: "admin",
	}
	if marked {
		claims[mcpproof.RelayClaim] = true
	}
	for k, v := range extra {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	return relayedRequest(claims, header, admitted)
}

// relayedRequest sends claims as the bearer with the acting mode header, admitted as a relayed call or not.
func relayedRequest(claims jwt.MapClaims, header string, admitted bool) *http.Request {
	req := sessionTestRequest(claims)
	if header != "" {
		req.Header.Set(ActingModeHeader, header)
	}
	if admitted {
		req = req.WithContext(mcpproof.WithRelayed(req.Context(), extractBearerToken(req)))
	}
	return req
}

// noMembership is a project whose studio_members has no row for anyone, as for a platform account
// with no linked project user.
func noMembership(check SessionCheck) Config {
	cfg := sessionTestConfig(check)
	cfg.StudioRole = func(string) (string, bool) { return "", false }
	return cfg
}

func TestAProvenElevatedRelayTokenIsAdmittedWithNoMembershipAsTheRoleItCarries(t *testing.T) {
	res := ResolveAccess(elevatedRequest("elevated", true, true, nil), noMembership(nil))
	if !res.Allowed || res.Sub != "acct-1" || res.Role != "admin" || res.Permissions == nil || !res.Permissions.ElevatedSQL {
		t.Fatalf("allowed=%v sub=%q role=%q msg=%q, want an elevated admin admission for acct-1", res.Allowed, res.Sub, res.Role, res.Message)
	}
}

func TestADeveloperRelayGetsDeveloperPermissionsAndIsAuditedAsDeveloper(t *testing.T) {
	res := ResolveAccess(elevatedRequest("elevated", true, true, jwt.MapClaims{mcpproof.RoleClaim: "developer"}), noMembership(nil))
	dev, _ := PermissionsForRole("developer")
	admin, _ := PermissionsForRole(RoleAdmin)
	if !res.Allowed || res.Role != "developer" || res.Permissions == nil || *res.Permissions != dev {
		t.Fatalf("allowed=%v role=%q perms=%+v, want the developer capability set", res.Allowed, res.Role, res.Permissions)
	}
	if dev == admin || res.Permissions.ManageMembers {
		t.Fatalf("a developer relay must not hold admin powers: %+v", res.Permissions)
	}
}

func TestAnElevatedRelayTokenWhoseRoleCannotElevateOrIsUnknownIsRefused(t *testing.T) {
	for _, role := range []string{"viewer", "editor", "billing", "owner", "service_role", ""} {
		req := elevatedRequest("elevated", true, true, jwt.MapClaims{mcpproof.RoleClaim: role})
		if res := ResolveAccess(req, noMembership(nil)); res.Allowed {
			t.Errorf("role claim %q was admitted as %q", role, res.Role)
		}
	}
	if res := ResolveAccess(elevatedRequest("elevated", true, true, jwt.MapClaims{mcpproof.RoleClaim: nil}), noMembership(nil)); res.Allowed {
		t.Error("a token with no role claim was admitted")
	}
}

func TestAnElevatedRelayTokenSkipsTheSessionCheckLikeAnyRelayedCall(t *testing.T) {
	ended := func(context.Context, string) error { return ErrSessionEnded }
	res := ResolveAccess(elevatedRequest("elevated", true, true, nil), noMembership(ended))
	if !res.Allowed {
		t.Fatalf("a relayed call has no project session to check, got %q", res.Message)
	}
}

func TestAnElevatedRelayTokenIsRefusedUnlessEveryRelayConditionHolds(t *testing.T) {
	cases := map[string]*http.Request{
		"no relay marker":             elevatedRequest("elevated", false, true, nil),
		"marker without admission":    elevatedRequest("elevated", true, false, nil),
		"no marker, no admission":     elevatedRequest("elevated", false, false, nil),
		"studio header":               elevatedRequest("studio", true, true, nil),
		"self header":                 elevatedRequest("self", true, true, nil),
		"no mode header":              elevatedRequest("", true, true, nil),
		"studio mode claim":           elevatedRequest("elevated", true, true, jwt.MapClaims{mcpproof.ModeClaim: "studio"}),
		"no mode claim":               elevatedRequest("elevated", true, true, jwt.MapClaims{mcpproof.ModeClaim: nil}),
		"no subject":                  elevatedRequest("elevated", true, true, jwt.MapClaims{"sub": ""}),
		"another audience":            elevatedRequest("elevated", true, true, jwt.MapClaims{"aud": "https://mcp.supatype.com/mcp"}),
		"marker is not a boolean":     elevatedRequest("elevated", false, true, jwt.MapClaims{mcpproof.RelayClaim: "true"}),
		"service_role in place of it": elevatedRequest("elevated", true, true, jwt.MapClaims{"role": "service_role"}),
	}
	for name, req := range cases {
		if res := ResolveAccess(req, noMembership(nil)); res.Allowed {
			t.Errorf("%s: admitted as %q, want a refusal", name, res.Role)
		}
	}
}

func TestAServiceRoleTokenIsNoLongerAdmittedByTheRelayPath(t *testing.T) {
	req := elevatedRequest("elevated", true, true, jwt.MapClaims{"role": "service_role"})
	if res := ResolveAccess(req, noMembership(nil)); res.Allowed {
		t.Fatalf("a service_role token was admitted as %q: only the sentinel role is", res.Role)
	}
}

func TestAnElevatedRelayTokenSignedWithAnotherSecretIsRefused(t *testing.T) {
	cfg := noMembership(nil)
	cfg.JWTSecret = "not-the-secret-the-token-was-signed-with"
	if res := ResolveAccess(elevatedRequest("elevated", true, true, nil), cfg); res.Allowed {
		t.Fatal("a token this project did not sign was admitted")
	}
}

// A linked user's relayed token is bound to its mode as well: the header may not be switched.
func linkedRelayRequest(mode, header string) *http.Request {
	claims := jwt.MapClaims{"sub": "u1", "role": "authenticated", "aud": "authenticated", mcpproof.RelayClaim: true}
	if mode != "" {
		claims[mcpproof.ModeClaim] = mode
	}
	return relayedRequest(claims, header, true)
}

func TestAMarkedTokenThatWasNotAdmittedAsARelayedCallIsRefusedEvenWithNoSessionCheck(t *testing.T) {
	claims := jwt.MapClaims{"sub": "u1", "role": "authenticated", "aud": "authenticated", mcpproof.RelayClaim: true, mcpproof.ModeClaim: "studio"}
	if res := ResolveAccess(relayedRequest(claims, "studio", false), sessionTestConfig(nil)); res.Allowed {
		t.Fatal("a token carrying the relay marker that the gateway did not admit was judged as an ordinary user token")
	}
}

func TestALinkedUsersRelayedTokenIsBoundToItsMode(t *testing.T) {
	cfg := sessionTestConfig(nil)
	allowed := map[string]*http.Request{
		"studio token, studio header":     linkedRelayRequest("studio", "studio"),
		"elevated token, elevated header": linkedRelayRequest("elevated", "elevated"),
	}
	for name, req := range allowed {
		if !ResolveAccess(req, cfg).Allowed {
			t.Errorf("%s: refused", name)
		}
	}
	refused := map[string]*http.Request{
		"studio token, elevated header": linkedRelayRequest("studio", "elevated"),
		"elevated token, studio header": linkedRelayRequest("elevated", "studio"),
		"studio token, no header":       linkedRelayRequest("studio", ""),
		"no mode claim":                 linkedRelayRequest("", "studio"),
		"unknown mode claim":            linkedRelayRequest("self", "self"),
	}
	for name, req := range refused {
		if res := ResolveAccess(req, cfg); res.Allowed {
			t.Errorf("%s: admitted", name)
		}
	}
}
