package modelhooks

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// Later saves wait for a large one unless the schema says otherwise, so a manifest that says nothing,
// as every one from before the setting does, must mean that they wait.
func TestOnlyAnExplicitFalseLetsLaterSavesGoAhead(t *testing.T) {
	for setting, skip := range map[string]bool{"": false, `, "waitForLargeSaves": true`: false, `, "waitForLargeSaves": false`: true} {
		var hooks map[string]proxy.TableHooks
		if err := json.Unmarshal([]byte(`{"posts": {"afterChange": {"function": "index-post"`+setting+`}}}`), &hooks); err != nil {
			t.Fatal(err)
		}
		if got := ViewsFromManifest(hooks)["posts"][EventAfterChange].SkipLargeSaves; got != skip {
			t.Errorf("%q: skip is %v, want %v", setting, got, skip)
		}
	}
}
