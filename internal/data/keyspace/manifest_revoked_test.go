package keyspace

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func TestTenantConfigCarriesRevokedAPIKeyIDs(t *testing.T) {
	var tc TenantConfig
	if err := json.Unmarshal([]byte(`{"revoked_api_key_ids":["k1","k2"]}`), &tc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	m := &proxy.RouteManifest{}
	tc.mergeRoutingInto(m)
	if len(m.RevokedAPIKeyIDs) != 2 || m.RevokedAPIKeyIDs[0] != "k1" || m.RevokedAPIKeyIDs[1] != "k2" {
		t.Fatalf("revoked ids merged as %v", m.RevokedAPIKeyIDs)
	}
}

func TestTenantConfigClearsRevokedAPIKeyIDsWhenListIsEmpty(t *testing.T) {
	m := &proxy.RouteManifest{RevokedAPIKeyIDs: []string{"old"}}
	tc := TenantConfig{RevokedAPIKeyIDs: []string{}}
	tc.mergeRoutingInto(m)
	if m.RevokedAPIKeyIDs == nil || len(m.RevokedAPIKeyIDs) != 0 {
		t.Fatalf("empty list should clear, got %#v", m.RevokedAPIKeyIDs)
	}
}
