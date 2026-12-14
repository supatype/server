package spec

import "testing"

func TestTenantMatcherIsNilWithoutAPattern(t *testing.T) {
	re, err := Integration{Name: "acme"}.TenantMatcher()
	if re != nil || err != nil {
		t.Errorf("got %v, %v; want no matcher and no error", re, err)
	}
}

func TestTenantMatcherCompilesAHandBuiltIntegrationAndReportsABadPattern(t *testing.T) {
	re, err := Integration{Name: "acme", TenantPattern: `[a-z]+`}.TenantMatcher()
	if err != nil || !re.MatchString("abc") || re.MatchString("abc1") {
		t.Errorf("the pattern is not anchored: %v, %v", re, err)
	}
	if _, err := (Integration{Name: "acme", TenantPattern: "("}).TenantMatcher(); err == nil {
		t.Error("a pattern that does not compile was accepted")
	}
}

func TestFromManifestCarriesTheCompiledTenantPattern(t *testing.T) {
	it := Integration{Name: "acme", TenantPattern: `[a-z]+`}
	set, errs := FromManifest(map[string]Integration{"acme": it}, nil, nil)
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	built, _ := set.Integration("acme")
	if built.tenantRe == nil {
		t.Fatal("the set did not keep the compiled pattern")
	}
	if it.tenantRe != nil {
		t.Error("the manifest's own integration was changed")
	}
	re, err := built.TenantMatcher()
	if err != nil || re != built.tenantRe {
		t.Errorf("TenantMatcher recompiled: %v, %v", re, err)
	}
}
