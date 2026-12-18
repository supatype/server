package studioauth

import (
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/jwtsecret"
)

func TestAnAdminTokenSignedBeforeARotationIsAcceptedInsideTheWindowAndRefusedAfter(t *testing.T) {
	const previous = "the-secret-before-the-rotation-32-chars-long"
	expiry := time.Unix(2_000_000_000, 0)
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "user-1", "role": "admin", "exp": expiry.Add(24 * time.Hour).Unix(),
	}).SignedString([]byte(previous))
	if err != nil {
		t.Fatal(err)
	}
	at := func(now time.Time) jwtsecret.Set {
		return jwtsecret.New(testSecret, jwtsecret.FormatPrevious(previous, expiry), func() time.Time { return now })
	}
	// jwt validates exp against the real clock, so keep the token alive for the test's wall time.
	if got := VerifyBearerToken(tok, at(expiry.Add(-time.Minute)), DefaultAdminRoles); got.Message == msgInvalidToken {
		t.Errorf("inside the window the old token must verify, got %q", got.Message)
	}
	if got := VerifyBearerToken(tok, at(expiry.Add(time.Minute)), DefaultAdminRoles); got.Message != msgInvalidToken {
		t.Errorf("after the window the old token must be refused as invalid, got %q", got.Message)
	}
}
