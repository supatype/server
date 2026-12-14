package schedules

import (
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
)

func TestTheInternalTokenIsSignedWithTheSecretAndNamesTheJob(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 1, 0, 0, time.UTC)
	raw, err := MintToken(secret, "nightly", now, 10*time.Second)
	if err != nil || raw == "" {
		t.Fatalf("MintToken = %q, %v", raw, err)
	}
	claims := jwt.MapClaims{}
	parse := func(key string) error {
		_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return []byte(key), nil },
			jwt.WithValidMethods([]string{"HS256"}), jwt.WithTimeFunc(func() time.Time { return now }))
		return err
	}
	if err := parse(secret); err != nil {
		t.Fatalf("the token does not verify with the secret that signed it: %v", err)
	}
	if err := parse("another-secret"); err == nil {
		t.Error("the token verifies with a secret that did not sign it")
	}
	if claims["iss"] != Issuer || claims["sub"] != "schedule:nightly" || claims[JobClaim] != "nightly" {
		t.Errorf("claims = %v", claims)
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || !exp.Time.Equal(now.Add(10*time.Second+slack)) {
		t.Errorf("exp = %v, %v; want the timeout and %v after the moment it was made", exp, err, slack)
	}
}

func TestThereIsNoTokenWithoutASecret(t *testing.T) {
	if raw, err := MintToken("", "nightly", time.Now(), time.Second); raw != "" || err != nil {
		t.Errorf("MintToken with no secret = %q, %v; want nothing", raw, err)
	}
}
