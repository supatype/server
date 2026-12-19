package restcache

import (
	"testing"
	"time"

	"github.com/supatype/server/internal/jwtsecret"
)

func TestIdentityOfATokenSignedBeforeARotationFollowsTheWindow(t *testing.T) {
	expiry := time.Unix(2_000_000_000, 0)
	value := token(t, "old-secret", jwtClaims{Role: "authenticated", Sub: "user-1"})
	at := func(now time.Time) jwtsecret.Set {
		return jwtsecret.New(jwtSecret, jwtsecret.FormatPrevious("old-secret", expiry), func() time.Time { return now })
	}
	if got := IdentityForCache(bearer(value), at(expiry.Add(-time.Second)), false); got != "authenticated:user-1" {
		t.Errorf("inside the window the old token keeps its identity, got %q", got)
	}
	if got := IdentityForCache(bearer(value), at(expiry), false); got == "authenticated:user-1" {
		t.Errorf("after the window the old token must fall back to an opaque identity, got %q", got)
	}
}
