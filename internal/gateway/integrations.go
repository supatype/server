package gateway

import (
	"fmt"
	"net/http"
	"time"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations"
	"github.com/supatype/server/internal/integrations/connections"
	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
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
// halves seal and open with the same keys and the environment is read once. publicURL is the address
// outside services reach this project on.
func integrationsDeps(cfg *config.Config, enc conf.DatabaseEncryptionConfiguration, publicURL string, manifest func() *proxy.RouteManifest, inProcessDeno, perTenant bool) (integrations.Deps, error) {
	cipher, err := newIntegrationsCipher(enc)
	if err != nil {
		return integrations.Deps{}, fmt.Errorf("integrations: database encryption settings: %w", err)
	}
	held := orEmptyManifest(manifest)
	return integrations.Deps{
		Manifest:             held,
		Hooks:                integrationHooks(cfg, held, inProcessDeno, 0),
		LongHooks:            integrationHooks(cfg, held, inProcessDeno, longHookTimeout),
		PublicURL:            publicURL,
		Actor:                studioActor,
		NonProduction:        cfg.NonProd.Bool(),
		DSN:                  cfg.SQLDSN(),
		ServiceRoleKey:       func() string { return cfg.ServiceRoleKey },
		Schema:               cfg.SQLSchema,
		PerTenant:            perTenant,
		EventRetention:       cfg.IntegrationsEventRetention,
		FailedEventRetention: cfg.IntegrationsFailedEventRetention,
		Cipher:               cipher,

		AllowPrivateAddresses: cfg.IntegrationsAllowPrivateAddresses,
	}, nil
}

// longHookTimeout is how long a connection's setup or catch-up hook may take for one call. Each asks
// the outside service many things.
const longHookTimeout = 60 * time.Second

// studioActor is the Studio user a request acts for, as Studio's proxy names them. The proxy strips
// the header from what a browser sends, and the routes that read it take the service role.
func studioActor(r *http.Request) string { return r.Header.Get(studioauth.StudioActorHeader) }

// integrationHooks runs the hook functions an integration's transform and handlers name, on the same
// dispatcher and worker address the after hooks use. No timeout means the one for a single event.
func integrationHooks(cfg *config.Config, manifest func() *proxy.RouteManifest, inProcessDeno bool, timeout time.Duration) eventsync.HookCaller {
	return eventsync.DispatcherCaller{
		Dispatcher: hookDispatcher(cfg),
		Resolve:    hookResolver(cfg, manifest, inProcessDeno),
		TimeoutMs:  int(timeout.Milliseconds()),
	}
}

// newIntegrationsService builds the integrations service for this process. It always exists, so its
// routes answer 503 with a reason rather than falling through to the application catch-all: in
// per-tenant manifest mode, or with no database DSN, it is simply never ready. A database encryption
// setting it cannot use stops the server from starting.
func newIntegrationsService(cfg *config.Config, enc conf.DatabaseEncryptionConfiguration, publicURL string, manifest func() *proxy.RouteManifest, inProcessDeno, perTenant bool) (*integrations.Service, error) {
	deps, err := integrationsDeps(cfg, enc, publicURL, manifest, inProcessDeno, perTenant)
	if err != nil {
		return nil, err
	}
	return integrations.New(deps), nil
}
