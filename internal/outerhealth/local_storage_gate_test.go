package outerhealth

import (
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

// A local store that is not mounted answers 503, so health says disabled rather
// than probing its directory.
func TestTheProbeFollowsTheLocalStoreOptIn(t *testing.T) {
	for _, optIn := range []bool{false, true} {
		cfg := &config.Config{StorageProvider: "local", StoragePath: t.TempDir(), StorageAllowLocal: optIn}
		probes := ProbeConfigFrom(cfg, &proxy.RouteManifest{Schema: "public"}, "")
		if probes.StorageDisabled == optIn {
			t.Errorf("opt-in %v: StorageDisabled = %v", optIn, probes.StorageDisabled)
		}
	}
}
