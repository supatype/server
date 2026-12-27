package keyspace

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func TestATenantConfigCarriesFunctionCORSToTheManifest(t *testing.T) {
	var tc TenantConfig
	if err := json.Unmarshal([]byte(`{"function_cors":{"hook":"self"}}`), &tc); err != nil {
		t.Fatal(err)
	}
	m := &proxy.RouteManifest{}
	tc.mergeRoutingInto(m)
	if string(m.FunctionCORS["hook"]) != `"self"` {
		t.Errorf("function_cors = %v", m.FunctionCORS)
	}
}
