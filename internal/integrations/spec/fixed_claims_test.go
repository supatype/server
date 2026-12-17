package spec

import (
	"encoding/json"
	"strings"
	"testing"
)

const signInWithFixedClaims = `{
  "name": "acme",
  "signIn": {
    "verify": {"alg": "HS256", "secret": {"env": ["ACME_SECRET"]}},
    "issuer": "https://auth.example.com",
    "audience": "client-1",
    "subject": ["sub"],
    "fixedClaims": {"app_metadata.role": "member", "app_metadata.plan": "pro"},
    "leewaySeconds": 30,
    "sessionLifetimeSeconds": 3600
  }
}`

func TestSignInParsesFixedClaims(t *testing.T) {
	it := mustIntegration(t, signInWithFixedClaims)
	want := map[string]string{"app_metadata.role": "member", "app_metadata.plan": "pro"}
	if len(it.SignIn.FixedClaims) != 2 || it.SignIn.FixedClaims["app_metadata.role"] != "member" || it.SignIn.FixedClaims["app_metadata.plan"] != "pro" {
		t.Fatalf("fixed claims = %+v, want %+v", it.SignIn.FixedClaims, want)
	}
	if err := it.Validate("acme"); err != nil {
		t.Fatalf("a signIn with fixed claims was refused: %v", err)
	}
}

func TestSignInWithoutFixedClaimsHasNone(t *testing.T) {
	it := mustIntegration(t, sampleIntegration)
	if it.SignIn.FixedClaims != nil {
		t.Fatalf("fixed claims = %+v, want none", it.SignIn.FixedClaims)
	}
}

func TestCloningFixedClaimsSharesNothing(t *testing.T) {
	it := mustIntegration(t, signInWithFixedClaims)
	cp := it.Clone()
	cp.SignIn.FixedClaims["app_metadata.role"] = "changed"
	delete(cp.SignIn.FixedClaims, "app_metadata.plan")
	if it.SignIn.FixedClaims["app_metadata.role"] != "member" || it.SignIn.FixedClaims["app_metadata.plan"] != "pro" {
		t.Errorf("a change to the clone reached the original: %+v", it.SignIn.FixedClaims)
	}
}

func TestFixedClaimsRoundTripThroughJSON(t *testing.T) {
	it := mustIntegration(t, signInWithFixedClaims)
	out, err := json.Marshal(it.SignIn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"fixedClaims":`) || strings.Contains(string(out), `"fixed_claims":`) {
		t.Errorf("compiled JSON should use the camelCase tag fixedClaims: %s", out)
	}
	var back SignIn
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back.FixedClaims["app_metadata.role"] != "member" || back.FixedClaims["app_metadata.plan"] != "pro" {
		t.Errorf("fixed claims did not round-trip: %+v", back.FixedClaims)
	}
}
