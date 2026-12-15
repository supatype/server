package sync

import (
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// ruleSet is the acme set with the "people/erase" topic replaced by rule, and the event tenant
// read from an unsigned header or, when unsigned is false, from a body path the signature covers.
func ruleSet(unsigned bool, rule spec.ErasureRule) *spec.Set {
	set := acmeSet(unsigned, orderSource())
	it := set.Integrations["acme"]
	if !unsigned {
		it.Events.Tenant = &spec.Locator{Body: "account.id"}
	}
	it.TenantPattern = `[a-z0-9.-]+`
	it.Erasure = map[string]spec.ErasureRule{"people/erase": rule}
	set.Integrations["acme"] = it
	return set
}

func personRule() spec.ErasureRule {
	return spec.ErasureRule{EraseSubject: "person.id", Tenant: &spec.BodyPath{Body: "account.id"}}
}

func refused(t *testing.T, got fakeEvent, want string) {
	t.Helper()
	if got.state != store.EventDead || !strings.Contains(got.reason, want) {
		t.Errorf("state = %s (%q), want dead with %q", got.state, got.reason, want)
	}
}

func TestAnErasureWithAMissingRequiredPathIsRefusedAndNotRun(t *testing.T) {
	rule := personRule()
	rule.Requires = []string{"person", "account"}
	r := newRig(t, ruleSet(true, rule))
	refused(t, r.run(t, newEvent("people/erase", `{"person":{"id":"p-1"}}`)), `requires "account"`)
	if len(r.eraser.calls) != 0 {
		t.Errorf("the eraser ran on a body that lacks a required path")
	}
}

func TestAnErasureWithANullRequiredPathIsRefused(t *testing.T) {
	rule := personRule()
	rule.Requires = []string{"person"}
	r := newRig(t, ruleSet(true, rule))
	refused(t, r.run(t, newEvent("people/erase", `{"person":null,"account":{"id":"acct-42"}}`)), `requires "person"`)
}

func TestAnErasureWithAForbiddenPathIsRefusedEvenWhenItIsNull(t *testing.T) {
	rule := personRule()
	rule.Forbids = []string{"org"}
	for _, body := range []string{
		`{"person":{"id":"p-1"},"account":{"id":"acct-42"},"org":{"id":"o-1"}}`,
		`{"person":{"id":"p-1"},"account":{"id":"acct-42"},"org":null}`,
	} {
		r := newRig(t, ruleSet(true, rule))
		refused(t, r.run(t, newEvent("people/erase", body)), `forbids "org"`)
		if len(r.eraser.calls) != 0 {
			t.Errorf("the eraser ran on a body with a forbidden path: %s", body)
		}
	}
}

func TestTheGuardsAreCheckedBeforeTheUnsignedRefusal(t *testing.T) {
	r := newRig(t, ruleSet(true, spec.ErasureRule{EraseSubject: "person.id", Requires: []string{"person.email"}}))
	refused(t, r.run(t, newEvent("people/erase", `{"person":{"id":"p-1"}}`)), `requires "person.email"`)
}

func TestABodyTenantMakesAnUnsignedErasureUsable(t *testing.T) {
	rule := personRule()
	rule.Requires = []string{"person"}
	rule.Forbids = []string{"org"}
	r := newRig(t, ruleSet(true, rule))
	ev := newEvent("people/erase", `{"person":{"id":"p-1"},"account":{"id":"acct-42"}}`)
	ev.Tenant = "acct-42"
	if got := r.run(t, ev); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.eraser.calls) != 1 || r.eraser.calls[0].tenant != "acct-42" || r.eraser.calls[0].rule.EraseSubject != "person.id" {
		t.Errorf("calls = %+v", r.eraser.calls)
	}
}

func TestAHeaderTenantThatDiffersFromTheBodyTenantIsRefused(t *testing.T) {
	r := newRig(t, ruleSet(true, personRule()))
	ev := newEvent("people/erase", `{"person":{"id":"p-1"},"account":{"id":"acct-42"}}`)
	ev.Tenant = "acct-99"
	refused(t, r.run(t, ev), "does not match the tenant in the signed body")
	if len(r.eraser.calls) != 0 {
		t.Errorf("the eraser ran although the two tenants differ")
	}
	if strings.Contains(r.store.get(ev.ID).reason, "acct-") {
		t.Errorf("the refusal carries a tenant value: %q", r.store.get(ev.ID).reason)
	}
}

func TestABodyTenantThatIsNotUsableIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"missing": `{"person":{"id":"p-1"}}`,
		"empty":   `{"person":{"id":"p-1"},"account":{"id":""}}`,
		"number":  `{"person":{"id":"p-1"},"account":{"id":42}}`,
		"object":  `{"person":{"id":"p-1"},"account":{"id":{"a":1}}}`,
		"pattern": `{"person":{"id":"p-1"},"account":{"id":"Not Allowed!"}}`,
	} {
		r := newRig(t, ruleSet(true, personRule()))
		ev := newEvent("people/erase", body)
		got := r.run(t, ev)
		if got.state != store.EventDead || !strings.Contains(got.reason, `tenant.body "account.id"`) || len(r.eraser.calls) != 0 {
			t.Errorf("%s: state = %s (%q) calls=%d", name, got.state, got.reason, len(r.eraser.calls))
		}
	}
}

func TestABodyTenantOnASignedTenantIsUsedWithoutAHeaderToCompare(t *testing.T) {
	r := newRig(t, ruleSet(false, personRule()))
	ev := newEvent("people/erase", `{"person":{"id":"p-1"},"account":{"id":"acct-42"}}`)
	ev.Tenant = "other"
	if got := r.run(t, ev); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.eraser.calls) != 1 || r.eraser.calls[0].tenant != "acct-42" {
		t.Errorf("calls = %+v, want the tenant the rule names", r.eraser.calls)
	}
}

func TestABodyTenantIsUsedWhenTheIntegrationHasNoTenantPattern(t *testing.T) {
	set := ruleSet(true, personRule())
	it := set.Integrations["acme"]
	it.TenantPattern = ""
	set.Integrations["acme"] = it
	r := newRig(t, set)
	ev := newEvent("people/erase", `{"person":{"id":"p-1"},"account":{"id":"Any Value"}}`)
	ev.Tenant = "Any Value"
	if got := r.run(t, ev); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
}

func TestABodyTenantIsUsedWhenTheIntegrationReadsNoEventTenant(t *testing.T) {
	set := ruleSet(false, personRule())
	set.Integrations["acme"].Events.Tenant = nil
	r := newRig(t, set)
	ev := newEvent("people/erase", `{"person":{"id":"p-1"},"account":{"id":"acct-42"}}`)
	ev.Tenant = ""
	if got := r.run(t, ev); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.eraser.calls) != 1 || r.eraser.calls[0].tenant != "acct-42" {
		t.Errorf("calls = %+v", r.eraser.calls)
	}
}

func TestABodyTenantIsRefusedWhenTheTenantPatternDoesNotCompile(t *testing.T) {
	set := ruleSet(true, personRule())
	it := set.Integrations["acme"]
	it.TenantPattern = "("
	set.Integrations["acme"] = it
	r := newRig(t, set)
	ev := newEvent("people/erase", `{"person":{"id":"p-1"},"account":{"id":"acct-42"}}`)
	ev.Tenant = "acct-42"
	refused(t, r.run(t, ev), "tenant pattern")
	if len(r.eraser.calls) != 0 {
		t.Errorf("the eraser ran although the tenant could not be checked")
	}
}

func TestAnUnsignedTenantWithNoBodyPathIsStillRefused(t *testing.T) {
	r := newRig(t, ruleSet(true, spec.ErasureRule{EraseSubject: "person.id"}))
	refused(t, r.run(t, newEvent("people/erase", `{"person":{"id":"p-1"}}`)), "signature does not cover")
	if len(r.eraser.calls) != 0 {
		t.Errorf("the eraser ran on an unsigned tenant")
	}
}

func TestAFallbackRuleReachesTheEraserWhole(t *testing.T) {
	rule := personRule()
	rule.EraseSubjectFallback = "person.email"
	r := newRig(t, ruleSet(true, rule))
	ev := newEvent("people/erase", `{"person":{"email":"person@example.test"},"account":{"id":"acct-42"}}`)
	ev.Tenant = "acct-42"
	if got := r.run(t, ev); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.eraser.calls) != 1 || r.eraser.calls[0].rule.EraseSubjectFallback != "person.email" {
		t.Errorf("calls = %+v", r.eraser.calls)
	}
}
