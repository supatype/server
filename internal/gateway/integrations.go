package gateway

import (
	"fmt"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations"
	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/proxy"
)

// WithIntegrations gives the gateway the integrations service the bootstrap built, so its three
// route prefixes are mounted.
func WithIntegrations(s *integrations.Service) DepsOption {
	return func(d *Deps) { d.Integrations = s }
}

// newIntegrationsCipher builds the cipher that seals connection keys. It is a variable so a test can
// make the bootstrap's refusal reachable: conf.Validate already rejects every setting the real
// constructor would, so a loaded configuration cannot fail here.
var newIntegrationsCipher = connections.NewCipherFromConfig

// integrationsDeps gathers what the integrations service is built from. enc is the database
// encryption setting the auth part of the server was loaded with (Security.DBEncryption), so both
// halves seal and open with the same keys and the environment is read once.
func integrationsDeps(cfg *config.Config, enc conf.DatabaseEncryptionConfiguration, manifest func() *proxy.RouteManifest, perTenant bool) (integrations.Deps, error) {
	cipher, err := newIntegrationsCipher(enc)
	if err != nil {
		return integrations.Deps{}, fmt.Errorf("integrations: database encryption settings: %w", err)
	}
	return integrations.Deps{
		Manifest:             orEmptyManifest(manifest),
		DSN:                  cfg.SQLDSN(),
		ServiceRoleKey:       func() string { return cfg.ServiceRoleKey },
		Schema:               cfg.SQLSchema,
		PerTenant:            perTenant,
		EventRetention:       cfg.IntegrationsEventRetention,
		FailedEventRetention: cfg.IntegrationsFailedEventRetention,
		Cipher:               cipher,
	}, nil
}

// newIntegrationsService builds the integrations service for this process. It always exists, so its
// routes answer 503 with a reason rather than falling through to the application catch-all: in
// per-tenant manifest mode, or with no database DSN, it is simply never ready. A database encryption
// setting it cannot use stops the server from starting.
func newIntegrationsService(cfg *config.Config, enc conf.DatabaseEncryptionConfiguration, manifest func() *proxy.RouteManifest, perTenant bool) (*integrations.Service, error) {
	deps, err := integrationsDeps(cfg, enc, manifest, perTenant)
	if err != nil {
		return nil, err
	}
	return integrations.New(deps), nil
}
