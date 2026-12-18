package config

import (
	"testing"
	"time"

	"github.com/supatype/server/internal/jwtsecret"
)

func TestJWTSecretsCarriesThePreviousSecretFromItsEnvironmentValue(t *testing.T) {
	c := &Config{JWTSecret: "new", JWTSecretPrevious: jwtsecret.FormatPrevious("old", time.Now().Add(time.Hour))}
	if got := c.JWTSecrets().Accepted(); len(got) != 2 || got[0] != "new" || got[1] != "old" {
		t.Fatalf("want [new old], got %v", got)
	}
	c.JWTSecretPrevious = jwtsecret.FormatPrevious("old", time.Now().Add(-time.Hour))
	if got := c.JWTSecrets().Accepted(); len(got) != 1 || got[0] != "new" {
		t.Fatalf("an expired previous secret must not be accepted, got %v", got)
	}
	if c.JWTSecrets().Current() != "new" {
		t.Fatal("tokens are signed with the current secret")
	}
}
