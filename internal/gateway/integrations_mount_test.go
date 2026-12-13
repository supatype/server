package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations"
)

// The three prefixes of the integrations service are mounted where the bootstrap built one, with the
// prefix kept, and answer for themselves: a service that is not ready says so with a 503 rather than
// letting the request fall through to an upstream.
func TestTheIntegrationsPrefixesAreMountedWhenTheBootstrapBuiltAService(t *testing.T) {
	r := newRigWith(t, "dev", nil, []DepsOption{WithIntegrations(integrations.New(integrations.Deps{}))})
	for _, target := range []string{
		"/events/v1/acme",
		"/integrations/v1/events/replay",
		"/erasure/v1/subject",
	} {
		rec := r.do(http.MethodPost, target, asServiceRole)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "integrations_unavailable") {
			t.Errorf("POST %s: status = %d, body %s, want 503 integrations_unavailable", target, rec.Code, rec.Body.String())
		}
	}
	if _, reached := r.lastHit(); reached {
		t.Error("an integrations request reached an upstream; the service answers it itself")
	}
}
