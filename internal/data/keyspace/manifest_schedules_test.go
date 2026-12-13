package keyspace

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/proxy"
	schedspec "github.com/supatype/server/internal/schedules/spec"
)

// A managed project has no manifest file, so its timed jobs arrive in the tenant config and replace
// what the manifest held: a job the project removed has to stop.
func TestTenantConfigCarriesTheSchedules(t *testing.T) {
	var tc TenantConfig
	raw := `{"schedules":{"poll":{"function":"poll-stock","timeout":4000,"every":900}}}`
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	m := &proxy.RouteManifest{Schedules: map[string]schedspec.Schedule{"stale": {Function: "old", Every: 60}}}
	tc.mergeRoutingInto(m)
	if _, kept := m.Schedules["stale"]; kept || m.Schedules["poll"].Every != 900 || m.Schedules["poll"].Timeout != 4000 {
		t.Errorf("schedules = %+v", m.Schedules)
	}
	tc.Schedules["poll"] = schedspec.Schedule{Function: "changed"}
	if m.Schedules["poll"].Function != "poll-stock" {
		t.Error("the merged manifest shares memory with the tenant config")
	}
}

func TestATenantConfigWithoutSchedulesLeavesTheManifestsAlone(t *testing.T) {
	m := &proxy.RouteManifest{Schedules: map[string]schedspec.Schedule{"poll": {Function: "f", Every: 900}}}
	(&TenantConfig{}).mergeRoutingInto(m)
	if len(m.Schedules) != 1 {
		t.Errorf("an absent key changed the manifest: %+v", m.Schedules)
	}
	(&TenantConfig{Schedules: map[string]schedspec.Schedule{}}).mergeRoutingInto(m)
	if len(m.Schedules) != 0 {
		t.Errorf("an empty map did not clear the schedules: %+v", m.Schedules)
	}
}
