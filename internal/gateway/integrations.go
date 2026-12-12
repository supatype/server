package gateway

import (
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations"
	"github.com/supatype/server/internal/proxy"
)

// WithIntegrations gives the gateway the integrations service the bootstrap built, so its three
// route prefixes are mounted.
func WithIntegrations(s *integrations.Service) DepsOption {
	return func(d *Deps) { d.Integrations = s }
}

// newIntegrationsService builds the integrations service for this process. It always exists, so its
// routes answer 503 with a reason rather than falling through to the application catch-all: in
// per-tenant manifest mode, or with no database DSN, it is simply never ready.
func newIntegrationsService(cfg *config.Config, manifest func() *proxy.RouteManifest, perTenant bool) *integrations.Service {
	return integrations.New(integrations.Deps{
		Manifest:             orEmptyManifest(manifest),
		DSN:                  cfg.SQLDSN(),
		ServiceRoleKey:       func() string { return cfg.ServiceRoleKey },
		Schema:               cfg.SQLSchema,
		PerTenant:            perTenant,
		EventRetention:       cfg.IntegrationsEventRetention,
		FailedEventRetention: cfg.IntegrationsFailedEventRetention,
	})
}
