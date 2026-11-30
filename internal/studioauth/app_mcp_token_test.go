package studioauth

import (
	"errors"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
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
