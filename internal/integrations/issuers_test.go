package integrations

import (
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/spec"
)

// mapSecrets reads secrets from a map, standing in for the environment.
type mapSecrets map[string]string

func (m mapSecrets) Lookup(name string) (string, bool) {
	v, ok := m[name]
	return v, ok && v != ""
}

const (
	currentSecret  = "current-secret-0123456789abcdef-xx"
	previousSecret = "previous-secret-0123456789abcdef-x"
)

func hmacSignIn(ref []string) *spec.SignIn {
	return &spec.SignIn{
		Verify:   spec.Verify{Alg: "HS256", Secret: &spec.SecretRef{Env: ref}},
		Issuer:   "https://*.example.test/admin",
		Audience: spec.Value{Secret: &spec.SecretRef{Env: []string{"CLIENT_ID"}}},
		Tenant:   "dest|host", Subject: []string{"dest|host", "sub"},
		Claims:                 map[string]string{"app_metadata.account": "dest|host"},
		SessionLifetimeSeconds: 7200, LeewaySeconds: 20,
	}
}

func issuerHook(it spec.Integration, secrets spec.Secrets) (*SignIn, *logtest.Hook) {
	logger, hook := logtest.NewNullLogger()
	k := NewSignIn()
	k.log = logrus.NewEntry(logger)
	k.src.Store(&signInSource{
		set:     func() *spec.Set { return &spec.Set{Integrations: map[string]spec.Integration{it.Name: it}} },
		secrets: secrets,
	})
	return k, hook
}

func definedIntegration(ref []string) spec.Integration {
	return spec.Integration{Name: "acme", TenantPattern: `[a-z0-9-]+\.example\.test`, SignIn: hmacSignIn(ref)}
}

func TestADefinitionBecomesAnIssuerEntry(t *testing.T) {
	k, _ := issuerHook(definedIntegration([]string{"SIGNING"}), mapSecrets{"SIGNING": currentSecret, "CLIENT_ID": "client-1"})
	entries, unusable := k.TrustedIssuers()
	if len(unusable) != 0 || len(entries) != 1 {
		t.Fatalf("want one entry and none unusable, got %d and %v", len(entries), unusable)
	}
	e := entries[0]
	if e.Name != "acme" || e.Alg != "HS256" || e.Secret != currentSecret || e.Audience != "client-1" ||
		e.Tenant != "dest|host" || e.SessionLifetimeSeconds != 7200 || e.ClockSkewSeconds != 20 {
		t.Fatalf("entry does not follow the definition: %+v", e)
	}
}

func TestFixedClaimsFollowTheDefinition(t *testing.T) {
	it := definedIntegration([]string{"SIGNING"})
	it.SignIn.FixedClaims = map[string]string{"app_metadata.role": "member"}
	k, _ := issuerHook(it, mapSecrets{"SIGNING": currentSecret, "CLIENT_ID": "client-1"})
	entries, unusable := k.TrustedIssuers()
	if len(unusable) != 0 || len(entries) != 1 {
		t.Fatalf("want one entry and none unusable, got %d and %v", len(entries), unusable)
	}
	if entries[0].FixedClaims["app_metadata.role"] != "member" {
		t.Fatalf("fixed claims do not follow the definition: %+v", entries[0].FixedClaims)
	}
	entries[0].FixedClaims["app_metadata.role"] = "changed"
	if it.SignIn.FixedClaims["app_metadata.role"] != "member" {
		t.Error("a change to the entry reached the definition")
	}
}

func TestABadFixedClaimIsUnusableAndLogsNoSecret(t *testing.T) {
	cases := map[string]map[string]string{
		"duplicates a mapped claim": {"app_metadata.account": "other"},
		"reserved provider":         {"app_metadata.provider": "acme"},
		"reserved tenant":           {"app_metadata.tenant": "acme.example.test"},
		"user_metadata destination": {"user_metadata.plan": "pro"},
		"empty value":               {"app_metadata.plan": ""},
		"control character":         {"app_metadata.plan": "pro\n"},
	}
	for name, fixed := range cases {
		it := definedIntegration([]string{"SIGNING"})
		it.SignIn.FixedClaims = fixed
		k, hook := issuerHook(it, mapSecrets{"SIGNING": currentSecret, "CLIENT_ID": "client-1"})
		entries, unusable := k.TrustedIssuers()
		if len(entries) != 0 || len(unusable) != 1 || unusable[0].Name != "acme" {
			t.Fatalf("%s: want acme unusable, got %+v %v", name, entries, unusable)
		}
		assertNoSecretLogged(t, hook, 1)
	}
}

func TestARotatingSecretGivesOneEntryPerValue(t *testing.T) {
	k, _ := issuerHook(definedIntegration([]string{"SIGNING", "SIGNING_OLD"}),
		mapSecrets{"SIGNING": currentSecret, "SIGNING_OLD": previousSecret, "CLIENT_ID": "client-1"})
	entries, unusable := k.TrustedIssuers()
	if len(unusable) != 0 || len(entries) != 2 || entries[0].Secret != currentSecret || entries[1].Secret != previousSecret {
		t.Fatalf("want current then previous, got %+v %v", entries, unusable)
	}
}

func TestAKeySetDefinitionNeedsNoSecret(t *testing.T) {
	it := definedIntegration(nil)
	it.SignIn.Verify = spec.Verify{Alg: "RS256", JWKSURL: "https://keys.example.test/jwks"}
	k, _ := issuerHook(it, mapSecrets{"CLIENT_ID": "client-1"})
	entries, unusable := k.TrustedIssuers()
	if len(unusable) != 0 || len(entries) != 1 || entries[0].JWKSURL != "https://keys.example.test/jwks" {
		t.Fatalf("want one key-set entry, got %+v %v", entries, unusable)
	}
}

func TestADefinitionWithAMissingSecretIsUnusableAndLogsNoSecret(t *testing.T) {
	k, hook := issuerHook(definedIntegration([]string{"SIGNING"}), mapSecrets{"CLIENT_ID": "client-1", "OTHER": currentSecret})
	entries, unusable := k.TrustedIssuers()
	if len(entries) != 0 || len(unusable) != 1 || unusable[0].Name != "acme" || unusable[0].Issuer != "https://*.example.test/admin" {
		t.Fatalf("want acme unusable, got %+v %v", entries, unusable)
	}
	assertNoSecretLogged(t, hook, 1)
}

func TestADefinitionThatDoesNotValidateIsUnusableAndLogsNoSecret(t *testing.T) {
	k, hook := issuerHook(definedIntegration([]string{"SIGNING"}), mapSecrets{"SIGNING": "too-short-" + currentSecret[:0], "CLIENT_ID": "client-1"})
	entries, unusable := k.TrustedIssuers()
	if len(entries) != 0 || len(unusable) != 1 {
		t.Fatalf("a short secret should be refused, got %+v %v", entries, unusable)
	}
	assertNoSecretLogged(t, hook, 1)
}

func TestABadAudienceSecretIsUnusable(t *testing.T) {
	k, _ := issuerHook(definedIntegration([]string{"SIGNING"}), mapSecrets{"SIGNING": currentSecret})
	if entries, unusable := k.TrustedIssuers(); len(entries) != 0 || len(unusable) != 1 {
		t.Fatalf("an audience secret that is not set should be refused, got %+v %v", entries, unusable)
	}
}

func TestIntegrationsWithoutASignInAddNoIssuer(t *testing.T) {
	it := definedIntegration([]string{"SIGNING"})
	it.SignIn = nil
	k, _ := issuerHook(it, mapSecrets{})
	if entries, unusable := k.TrustedIssuers(); len(entries) != 0 || len(unusable) != 0 {
		t.Fatalf("want nothing, got %+v %v", entries, unusable)
	}
	if entries, unusable := NewSignIn().TrustedIssuers(); entries != nil || unusable != nil {
		t.Fatalf("an unbound hook has no issuers, got %+v %v", entries, unusable)
	}
	empty := NewSignIn()
	empty.src.Store(&signInSource{set: func() *spec.Set { return nil }})
	if entries, unusable := empty.TrustedIssuers(); entries != nil || unusable != nil {
		t.Fatalf("no set means no issuers, got %+v %v", entries, unusable)
	}
}

func assertNoSecretLogged(t *testing.T, hook *logtest.Hook, want int) {
	t.Helper()
	entries := hook.AllEntries()
	if len(entries) != want {
		t.Fatalf("want %d log lines, got %d", want, len(entries))
	}
	for _, e := range entries {
		line, _ := e.String()
		for _, secret := range []string{currentSecret, previousSecret, "client-1", "too-short-"} {
			if strings.Contains(line, secret) {
				t.Fatalf("a log line carries a secret value: %s", line)
			}
		}
		if e.Data["integration"] != "acme" {
			t.Fatalf("the line should name the integration: %+v", e.Data)
		}
	}
}
