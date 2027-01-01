package spec

import (
	"strings"
	"testing"
)

func TestAPastedConnectionNeedsASetupHookAndHasNoTenants(t *testing.T) {
	pasted := func(change func(*Integration)) Integration {
		it := Integration{Name: "acme", Connection: &Connection{
			Obtain: ObtainPasted, Setup: "acme-setup", BaseURL: "https://api.example.test",
			CatchUp: &CatchUp{Handler: "acme-catch-up", EverySeconds: 86400},
		}}
		if change != nil {
			change(&it)
		}
		return it
	}
	for want, change := range map[string]func(*Integration){
		"":                        nil,
		"needs a setup hook":      func(it *Integration) { it.Connection.Setup = "" },
		"tenantPattern does not":  func(it *Integration) { it.TenantPattern = "a" },
		"catchUp needs a handler": func(it *Integration) { it.Connection.CatchUp.Handler = "" },
		"must be at least 3600":   func(it *Integration) { it.Connection.CatchUp.EverySeconds = 60 },
		"need obtain pasted":      func(it *Integration) { it.Connection.Obtain = "token-exchange" },
	} {
		err := pasted(change).Validate("acme")
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	original := pasted(nil)
	clone := original.Clone()
	clone.Connection.CatchUp.Handler = "changed"
	if original.Connection.CatchUp.Handler != "acme-catch-up" {
		t.Error("a clone shares its catch-up")
	}
}
