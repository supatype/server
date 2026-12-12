package keyspace

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
)

// A managed project has no manifest file, so the three integration maps arrive in the tenant config
// and replace what the manifest held.
func TestTenantConfigCarriesTheIntegrationMaps(t *testing.T) {
	raw := `{"integrations":{"acme":{"name":"acme"}},
	  "sources":{"customers":{"model":"Customer","integration":"acme","id":"id","columns":{"id":"c"},"map":{"a":"b"}}},
	  "erasure":{"customers":{"personal":["a"]}}}`
	var tc TenantConfig
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	m := &proxy.RouteManifest{Integrations: map[string]spec.Integration{"stale": {Name: "stale"}}}
	tc.mergeRoutingInto(m)
	if _, kept := m.Integrations["stale"]; kept || m.Integrations["acme"].Name != "acme" {
		t.Errorf("integrations = %+v", m.Integrations)
	}
	if m.Sources["customers"].Model != "Customer" || m.Erasure["customers"].Personal[0] != "a" {
		t.Errorf("sources %+v erasure %+v", m.Sources, m.Erasure)
	}
	tc.Integrations["acme"] = spec.Integration{Name: "changed"}
	if m.Integrations["acme"].Name != "acme" {
		t.Error("the merged manifest shares memory with the tenant config")
	}
}

func TestATenantConfigWithoutTheMapsLeavesTheManifestAlone(t *testing.T) {
	m := &proxy.RouteManifest{Integrations: map[string]spec.Integration{"acme": {Name: "acme"}}}
	(&TenantConfig{}).mergeRoutingInto(m)
	if len(m.Integrations) != 1 {
		t.Errorf("an absent key changed the manifest: %+v", m.Integrations)
	}
}
