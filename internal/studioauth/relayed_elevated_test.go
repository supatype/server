package studioauth

import (
	"context"
	"net/http"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
)

// serviceRoleRequest is a call carrying a service_role token for platform account "acct-1", acting in
// mode, with the relay marker and the gateway's admission as asked.
func serviceRoleRequest(mode string, marked, admitted bool, extra jwt.MapClaims) *http.Request {
	claims := jwt.MapClaims{"sub": "acct-1", "role": "service_role", "aud": "authenticated"}
	if marked {
		claims[mcpproof.RelayClaim] = true
	}
	for k, v := range extra {
		claims[k] = v
	}
	req := sessionTestRequest(claims)
	if mode != "" {
		req.Header.Set(ActingModeHeader, mode)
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

func TestAProvenRelayedServiceRoleTokenIsAdmittedElevatedWithNoMembership(t *testing.T) {
	res := ResolveAccess(serviceRoleRequest("elevated", true, true, nil), noMembership(nil))
	if !res.Allowed || res.Sub != "acct-1" || res.Permissions == nil || !res.Permissions.ElevatedSQL {
		t.Fatalf("allowed=%v sub=%q msg=%q, want an elevated admission for acct-1", res.Allowed, res.Sub, res.Message)
	}
}

func TestARelayedServiceRoleTokenSkipsTheSessionCheckLikeAnyRelayedCall(t *testing.T) {
	ended := func(context.Context, string) error { return ErrSessionEnded }
	res := ResolveAccess(serviceRoleRequest("elevated", true, true, nil), noMembership(ended))
	if !res.Allowed {
		t.Fatalf("a relayed call has no project session to check, got %q", res.Message)
	}
}

func TestAServiceRoleTokenIsRefusedUnlessEveryRelayConditionHolds(t *testing.T) {
	cases := map[string]*http.Request{
		"no relay marker":          serviceRoleRequest("elevated", false, true, nil),
		"marker without admission": serviceRoleRequest("elevated", true, false, nil),
		"no marker, no admission":  serviceRoleRequest("elevated", false, false, nil),
		"studio mode":              serviceRoleRequest("studio", true, true, nil),
		"self mode":                serviceRoleRequest("self", true, true, nil),
		"no mode asked":            serviceRoleRequest("", true, true, nil),
		"no subject":               serviceRoleRequest("elevated", true, true, jwt.MapClaims{"sub": ""}),
		"another audience":         serviceRoleRequest("elevated", true, true, jwt.MapClaims{"aud": "https://mcp.supatype.com/mcp"}),
		"marker is not a boolean":  serviceRoleRequest("elevated", false, true, jwt.MapClaims{mcpproof.RelayClaim: "true"}),
	}
	for name, req := range cases {
		if res := ResolveAccess(req, noMembership(nil)); res.Allowed {
			t.Errorf("%s: admitted as %q, want a refusal", name, res.Role)
		}
	}
}

func TestARelayedAuthenticatedTokenGainsNothingFromTheServiceRolePath(t *testing.T) {
	req := serviceRoleRequest("elevated", true, true, jwt.MapClaims{"role": "authenticated"})
	if res := ResolveAccess(req, noMembership(nil)); res.Allowed {
		t.Fatalf("a token with another role claim and no membership was admitted as %q", res.Role)
	}
}

func TestAServiceRoleTokenSignedWithAnotherSecretIsRefused(t *testing.T) {
	req := serviceRoleRequest("elevated", true, true, nil)
	cfg := noMembership(nil)
	cfg.JWTSecret = "not-the-secret-the-token-was-signed-with"
	if res := ResolveAccess(req, cfg); res.Allowed {
		t.Fatal("a token this project did not sign was admitted")
	}
}
