package conf

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/jwtsecret"
)

// verifies runs every key lookup of c against token the way the auth middleware does.
func verifies(c *JWTConfiguration, token string) bool {
	for _, keyFunc := range c.KeyFuncs() {
		if _, err := jwt.NewParser(jwt.WithValidMethods([]string{"HS256"})).Parse(token, keyFunc); err == nil {
			return true
		}
	}
	return false
}

func TestAUserTokenSignedBeforeARotationVerifiesOnlyInsideTheWindow(t *testing.T) {
	old, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "u"}).SignedString([]byte("old-secret"))
	if err != nil {
		t.Fatal(err)
	}
	open := &JWTConfiguration{Secret: "new-secret", SecretPrevious: jwtsecret.FormatPrevious("old-secret", time.Now().Add(time.Minute))}
	if !verifies(open, old) {
		t.Error("inside the window the old token must verify")
	}
	closed := &JWTConfiguration{Secret: "new-secret", SecretPrevious: jwtsecret.FormatPrevious("old-secret", time.Now().Add(-time.Second))}
	if verifies(closed, old) {
		t.Error("after the window the old token must be refused")
	}
	none := &JWTConfiguration{Secret: "new-secret"}
	if verifies(none, old) {
		t.Error("with no previous secret the old token must be refused")
	}
}
