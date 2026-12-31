package proxy

import "testing"

func TestRouteManifestCarriesRevokedAPIKeyIDs(t *testing.T) {
	base := &RouteManifest{}
	MergeRouteManifest(base, &RouteManifest{RevokedAPIKeyIDs: []string{"k1", "k2"}})
	if len(base.RevokedAPIKeyIDs) != 2 || base.RevokedAPIKeyIDs[0] != "k1" {
		t.Fatalf("merged revoked ids = %v", base.RevokedAPIKeyIDs)
	}
	copied := CloneRouteManifest(base)
	copied.RevokedAPIKeyIDs[0] = "changed"
	if base.RevokedAPIKeyIDs[0] != "k1" {
		t.Fatalf("clone shares the revoked slice: base = %v", base.RevokedAPIKeyIDs)
	}
	MergeRouteManifest(base, &RouteManifest{RevokedAPIKeyIDs: []string{}})
	if base.RevokedAPIKeyIDs == nil || len(base.RevokedAPIKeyIDs) != 0 {
		t.Fatalf("empty overlay should clear, got %#v", base.RevokedAPIKeyIDs)
	}
}
