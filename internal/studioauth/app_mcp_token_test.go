package studioauth

import (
	"errors"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/studioctx"
)

func TestTheAppMCPUserTokenCarriesOnlyTheEndUserRole(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	caller := func(role any) jwt.MapClaims {
		c := jwt.MapClaims{"sub": "u1", "exp": now.Add(time.Hour).Unix()}
		if role != nil {
			c["role"] = role
		}
		return c
	}
	if _, err := MintAppMCPUserToken("secret-of-at-least-32-bytes-long!!", "authenticated", caller("authenticated"), now); err != nil {
		t.Fatalf("authenticated must mint: %v", err)
	}
	for _, role := range []any{"service_role", "supatype_auth_admin", "postgres", "anon", "", nil, 7} {
		_, err := MintAppMCPUserToken("secret-of-at-least-32-bytes-long!!", "authenticated", caller(role), now)
		if !errors.Is(err, ErrAppMCPRole) {
			t.Errorf("role %v: err = %v, want ErrAppMCPRole", role, err)
		}
	}
}

const toolTestSecret = "secret-of-at-least-32-bytes-long!!"

func toolCaller(now time.Time, extra map[string]any) jwt.MapClaims {
	c := jwt.MapClaims{"sub": "u1", "role": "authenticated", "exp": now.Add(time.Hour).Unix(), "scope": "mcp:read"}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func parseToken(t *testing.T, token string) jwt.MapClaims {
	t.Helper()
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return []byte(toolTestSecret), nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithTimeFunc(func() time.Time { return time.Unix(1_800_000_000, 0) })); err != nil {
		t.Fatal(err)
	}
	return claims
}

// H1, L4: a function's token names the tool it was minted for and carries the caller's MCP scopes, and the
// user claims are the ones every app MCP token has.
func TestAFunctionToolTokenNamesItsToolAndScopes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token, err := MintAppMCPToolToken(toolTestSecret, "authenticated", toolCaller(now, nil), "refund_order", []string{"mcp:read", "mcp:write"}, now)
	if err != nil {
		t.Fatal(err)
	}
	claims := parseToken(t, token)
	if claims[AppMCPToolClaim] != "refund_order" {
		t.Errorf("%s = %v, want refund_order", AppMCPToolClaim, claims[AppMCPToolClaim])
	}
	scopes, _ := claims[AppMCPScopesClaim].([]any)
	if len(scopes) != 2 || scopes[0] != "mcp:read" || scopes[1] != "mcp:write" {
		t.Errorf("scopes = %v", claims[AppMCPScopesClaim])
	}
	if _, has := claims["scope"]; has || claims["sub"] != "u1" || claims["role"] != "authenticated" {
		t.Errorf("claims = %v", claims)
	}
}

// H1: nothing a caller sends can put the tool claim in a token, or choose the scopes a function sees. The
// claim is the one thing a function trusts to know the call came through the gateway.
func TestNoCallerClaimCanSetTheToolClaimOrTheScopes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	forged := map[string]any{AppMCPToolClaim: "admin_tool", "SUPATYPE_MCP_TOOL": "admin_tool", "\u017fupatype_mcp_tool": "admin_tool", AppMCPScopesClaim: []string{"mcp:write"}}

	plain, err := MintAppMCPUserToken(toolTestSecret, "authenticated", toolCaller(now, forged), now)
	if err != nil {
		t.Fatal(err)
	}
	got := parseToken(t, plain)
	for name := range got {
		if studioctx.IsReservedClaim(name) {
			t.Errorf("a plain app token carried %q", name)
		}
	}

	token, err := MintAppMCPToolToken(toolTestSecret, "authenticated", toolCaller(now, forged), "real_tool", []string{"mcp:read"}, now)
	if err != nil {
		t.Fatal(err)
	}
	claims := parseToken(t, token)
	if claims[AppMCPToolClaim] != "real_tool" {
		t.Errorf("tool claim = %v, want the gateway's real_tool", claims[AppMCPToolClaim])
	}
	for name := range claims {
		if studioctx.IsReservedClaim(name) && name != AppMCPToolClaim {
			t.Errorf("a forged look-alike %q survived", name)
		}
	}
	if scopes, _ := claims[AppMCPScopesClaim].([]any); len(scopes) != 1 || scopes[0] != "mcp:read" {
		t.Errorf("scopes = %v, want the grant's own", claims[AppMCPScopesClaim])
	}
}

func TestAFunctionToolTokenRefusesWhatAnyAppTokenRefuses(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	if _, err := MintAppMCPToolToken(toolTestSecret, "authenticated", toolCaller(now, map[string]any{"role": "service_role"}), "t", nil, now); !errors.Is(err, ErrAppMCPRole) {
		t.Errorf("err = %v, want ErrAppMCPRole", err)
	}
	token, err := MintAppMCPToolToken(toolTestSecret, "authenticated", toolCaller(now, nil), "t", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if scopes, ok := parseToken(t, token)[AppMCPScopesClaim].([]any); !ok || len(scopes) != 0 {
		t.Errorf("no scopes must be an empty list, got %v", scopes)
	}
}

// A caller with no claims has nothing to mint a token from, for any of the app MCP's tokens.
func TestNoCallerClaimsMintNothing(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, claims := range []jwt.MapClaims{nil, {}} {
		if _, err := MintAppMCPUserToken(toolTestSecret, "authenticated", claims, now); err == nil {
			t.Error("a user token was minted from no claims")
		}
		if _, err := MintAppMCPToolToken(toolTestSecret, "authenticated", claims, "t", nil, now); err == nil {
			t.Error("a tool token was minted from no claims")
		}
	}
}
