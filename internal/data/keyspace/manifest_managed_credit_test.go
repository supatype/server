package keyspace

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func TestTenantConfigCarriesSiteCredit(t *testing.T) {
	m := &proxy.RouteManifest{}
	(&TenantConfig{}).mergeRoutingInto(m)
	if m.SiteCredit != nil {
		t.Fatalf("a config that says nothing set it: %v", *m.SiteCredit)
	}
	for _, want := range []bool{true, false} {
		tc := &TenantConfig{}
		body := map[bool]string{true: `{"site_credit":true}`, false: `{"site_credit":false}`}[want]
		if err := json.Unmarshal([]byte(body), tc); err != nil {
			t.Fatal(err)
		}
		tc.mergeRoutingInto(m)
		if m.SiteCredit == nil || *m.SiteCredit != want {
			t.Fatalf("%s: SiteCredit = %v", body, m.SiteCredit)
		}
		*m.SiteCredit = !want
		if *tc.SiteCredit != want {
			t.Fatal("the manifest shares the config's flag")
		}
	}
}
