package gateway

import (
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

// newSchedulesService builds the timed jobs for this process. It always exists, so server.go has no
// branch to take: where the feature cannot run (a server answering for many tenants from one process,
// whose databases one leader cannot follow, or no database to elect a leader in) the service says why
// and waits for shutdown.
func newSchedulesService(cfg *config.Config, manifest func() *proxy.RouteManifest, inProcessDeno, perTenant bool) *schedules.Service {
	held := orEmptyManifest(manifest)
	deps := schedules.Deps{Manifest: held, Invoker: scheduleInvoker(cfg, held, inProcessDeno)}
	switch {
	case perTenant:
		deps.Off = "per-tenant manifests: one leader cannot follow many project databases"
	case cfg.SQLDSN() == "":
		deps.Off = "no database DSN to elect a leader in"
	default:
		leader, err := schedules.NewPgLeader(cfg.SQLDSN())
		if err != nil {
			deps.Off = "cannot open the database: " + err.Error()
			break
		}
		deps.Leader = leader
	}
	return schedules.New(deps)
}

// scheduleInvoker calls a job's function where the after hooks' functions are called, and signs the
// call with the same secret.
func scheduleInvoker(cfg *config.Config, manifest func() *proxy.RouteManifest, inProcessDeno bool) *schedules.FunctionInvoker {
	return &schedules.FunctionInvoker{
		Resolve: func(function string) (string, error) {
			return hookUpstreamURL(cfg, manifest(), function, inProcessDeno)
		},
		Secret: cfg.JWTSecret,
	}
}
