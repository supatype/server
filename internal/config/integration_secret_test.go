package config

import "testing"

func TestIntegrationSecretReadsOnlyThePrefixedVariable(t *testing.T) {
	t.Setenv("SUPATYPE_INTEGRATION_ACME_KEY", "from-prefixed")
	t.Setenv("ACME_KEY", "from-bare")
	t.Setenv("SUPATYPE_JWT_SECRET", "must-not-be-reachable")
	if got, ok := IntegrationSecret("ACME_KEY"); !ok || got != "from-prefixed" {
		t.Errorf("got %q, %v", got, ok)
	}
	if _, ok := IntegrationSecret("JWT_SECRET"); ok {
		t.Error("a name outside the prefix was readable")
	}
}

func TestIntegrationSecretTreatsAnEmptyValueAsNotSet(t *testing.T) {
	t.Setenv("SUPATYPE_INTEGRATION_EMPTY", "")
	if _, ok := IntegrationSecret("EMPTY"); ok {
		t.Error("an empty value counted as set")
	}
}
