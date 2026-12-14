package proxy

import "github.com/supatype/server/internal/integrations/spec"

// mergeIntegrations takes the overlay's three integration maps wholesale, each on its own: they
// come from the same push, and a per-key merge would keep an integration, a synced model or an
// erasure entry the schema or definition dropped, which has to stop at once.
func mergeIntegrations(base, overlay *RouteManifest) {
	if overlay.Integrations != nil {
		base.Integrations = spec.CloneIntegrations(overlay.Integrations)
	}
	if overlay.Sources != nil {
		base.Sources = spec.CloneSources(overlay.Sources)
	}
	if overlay.Erasure != nil {
		base.Erasure = spec.CloneErasures(overlay.Erasure)
	}
}
