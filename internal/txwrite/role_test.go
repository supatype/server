package txwrite_test

import (
	"testing"

	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/txwrite"
)

// An external test: studioauth reaches data, which imports txwrite.
func TestAppRoleMatchesTheMintedRole(t *testing.T) {
	if txwrite.AppRole != studioauth.AppMCPRole {
		t.Fatalf("txwrite.AppRole %q and studioauth.AppMCPRole %q must be one role", txwrite.AppRole, studioauth.AppMCPRole)
	}
}
