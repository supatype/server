package spec

import (
	"strings"
	"testing"
)

// signedIntegration is a valid integration whose tenant is signed, so its erasure rules need no
// tenant path of their own.
func signedIntegration(t *testing.T) Integration {
	t.Helper()
	it := mustIntegration(t, sampleIntegration)
	it.Events.Tenant = &Locator{Body: "account.id"}
	return it
}

func TestAnErasureRuleReadsItsGuardsFromJSON(t *testing.T) {
	it := mustIntegration(t, `{"name":"acme","erasure":{"people/erase":{
		"eraseSubject":"person.id","eraseSubjectFallback":"person.email",
		"tenant":{"body":"account.id"},"requires":["person"],"forbids":["org"]}}}`)
	r := it.Erasure["people/erase"]
	if r.Tenant == nil || r.Tenant.Body != "account.id" || r.EraseSubjectFallback != "person.email" ||
		len(r.Requires) != 1 || r.Requires[0] != "person" || len(r.Forbids) != 1 || r.Forbids[0] != "org" {
		t.Errorf("rule = %+v", r)
	}
}

func TestErasureGuardsAreRefusedWhenMalformed(t *testing.T) {
	cases := map[string]func(*Integration){
		"tenant.body is empty": func(it *Integration) {
			it.Erasure["people/erase"] = ErasureRule{EraseSubject: "person.id", Tenant: &BodyPath{}}
		},
		"requires has an empty path": func(it *Integration) {
			it.Erasure["people/erase"] = ErasureRule{EraseSubject: "person.id", Requires: []string{"person", ""}}
		},
		"forbids has an empty path": func(it *Integration) {
			it.Erasure["people/erase"] = ErasureRule{EraseSubject: "person.id", Forbids: []string{""}}
		},
		"eraseSubjectFallback needs eraseSubject": func(it *Integration) {
			it.Erasure["account/erase"] = ErasureRule{EraseTenant: true, EraseSubjectFallback: "person.email"}
		},
		`erasure "install/removed": eraseSubjectFallback needs eraseSubject`: func(it *Integration) {
			it.Erasure["install/removed"] = ErasureRule{RemoveConnection: true, EraseSubjectFallback: "person.email"}
		},
	}
	for want, mutate := range cases {
		it := signedIntegration(t)
		mutate(&it)
		err := it.Validate("acme")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

func TestAnUnsignedTenantNeedsEveryErasureRuleToNameATenantPath(t *testing.T) {
	it := mustIntegration(t, sampleIntegration)
	it.Erasure = map[string]ErasureRule{
		"people/erase":    {EraseSubject: "customer.id"},
		"install/removed": {RemoveConnection: true, Tenant: &BodyPath{Body: "account.id"}},
	}
	err := it.Validate("acme")
	if err == nil || !strings.Contains(err.Error(), `erasure "people/erase" needs tenant.body`) {
		t.Fatalf("err = %v, want the rule without tenant.body named", err)
	}
	if strings.Contains(err.Error(), `"install/removed"`) {
		t.Errorf("the rule that names a tenant path was refused too: %v", err)
	}
	it.Erasure["people/erase"] = ErasureRule{EraseSubject: "customer.id", Tenant: &BodyPath{Body: "account.id"}}
	if err := it.Validate("acme"); err != nil {
		t.Errorf("every rule names a tenant path: %v", err)
	}
}

func TestASignedTenantNeedsNoTenantPathOnErasureRules(t *testing.T) {
	it := signedIntegration(t)
	it.Erasure["people/erase"] = ErasureRule{
		EraseSubject: "person.id", EraseSubjectFallback: "person.email",
		Requires: []string{"person"}, Forbids: []string{"org"},
	}
	if err := it.Validate("acme"); err != nil {
		t.Errorf("Validate: %v", err)
	}
	it.Events = nil
	if err := it.Validate("acme"); err != nil {
		t.Errorf("no events: %v", err)
	}
}

func TestCloningAnErasureRuleSharesNothing(t *testing.T) {
	it := signedIntegration(t)
	it.Erasure["people/erase"] = ErasureRule{
		EraseSubject: "person.id", Tenant: &BodyPath{Body: "account.id"},
		Requires: []string{"person"}, Forbids: []string{"org"},
	}
	cp := it.Clone()
	cp.Erasure["people/erase"].Tenant.Body = "changed"
	cp.Erasure["people/erase"].Requires[0] = "changed"
	cp.Erasure["people/erase"].Forbids[0] = "changed"
	got := it.Erasure["people/erase"]
	if got.Tenant.Body != "account.id" || got.Requires[0] != "person" || got.Forbids[0] != "org" {
		t.Errorf("a change to the clone reached the original: %+v", got)
	}
	if (ErasureRule{EraseTenant: true}).Clone().Tenant != nil {
		t.Error("a rule with no tenant path must clone with none")
	}
}
