package gateway

import (
	"errors"
	"net/http"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/functions"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/serviceswitch"
)

// WithSchedules gives the gateway the timed jobs service the bootstrap built, so its admin routes are
// mounted at /admin/v1/schedules.
func WithSchedules(s *schedules.Service) DepsOption {
	return func(d *Deps) { d.Schedules = s }
}

// schedulesAdminRoute is the timed jobs' admin API. It lives under /admin/v1 beside the functions admin
// API and is judged the same way: the service-role key, which Studio's proxy presents for an admin. The
// pattern is more specific than /admin/v1, so the router sends it here rather than to the admin API.
func schedulesAdminRoute() Route {
	return Route{
		Pattern: "/admin/v1/schedules",
		Verb:    MountAll,
		When:    func(d *Deps) bool { return d.Schedules != nil },
		Build: func(d *Deps) http.Handler {
			return functions.RequireServiceRoleMiddleware(d.Config)(d.Schedules.Handler())
		},
		Log: "mux: timed jobs admin API mounted at /admin/v1/schedules",
	}
}

// newSchedulesService builds the timed jobs for this process. It always exists, so server.go has no
// branch to take: where the feature cannot run (a server answering for many tenants from one process,
// whose databases one leader cannot follow, or no database to elect a leader in) the service says why
// and waits for shutdown.
func newSchedulesService(cfg *config.Config, manifest func() *proxy.RouteManifest, inProcessDeno, perTenant bool) *schedules.Service {
	held := orEmptyManifest(manifest)
	deps := schedules.Deps{
		Manifest: held, Invoker: scheduleInvoker(cfg, held, inProcessDeno),
		DefaultRetentionDays: cfg.JobRunRetentionDays,
	}
	switch {
	case perTenant:
		deps.Off = "per-tenant manifests: one leader cannot follow many project databases"
	case cfg.SQLDSN() == "":
		deps.Off = "no database DSN to elect a leader in"
	default:
		if err := openSchedulesDatabase(&deps, cfg.SQLDSN()); err != nil {
			deps.Off = "cannot open the database: " + err.Error()
		}
	}
	return schedules.New(deps)
}

// openSchedulesDatabase sets what deps needs of the project database, none of which connects yet.
func openSchedulesDatabase(deps *schedules.Deps, dsn string) error {
	leader, locks, err := schedules.NewPgLeaders(dsn)
	if err != nil {
		return err
	}
	queues, err := schedules.OpenPgQueueStore(dsn)
	if err != nil {
		return err
	}
	deps.Leader, deps.DSN, deps.Queues.Store, deps.Queues.Locks = leader, dsn, queues, locks
	return nil
}

// errFunctionsOff is why a job's function cannot be called while the project's functions service is off.
var errFunctionsOff = errors.New("the functions service is off")

// scheduleInvoker calls a job's function as the /functions/v1 proxy reaches it: the same upstream, and the
// same route on it. The internal token is minted with the project's JWT secret.
func scheduleInvoker(cfg *config.Config, manifest func() *proxy.RouteManifest, inProcessDeno bool) *schedules.FunctionInvoker {
	return &schedules.FunctionInvoker{
		Resolve: func(function string) (string, error) {
			return scheduleFunctionURL(cfg, manifest(), function, inProcessDeno)
		},
		Secret:       cfg.JWTSecret,
		WorkerSecret: cfg.WorkerSecret,
	}
}

// scheduleFunctionURL is the address of a job's edge function, or why there is none.
func scheduleFunctionURL(cfg *config.Config, m *proxy.RouteManifest, function string, inProcessDeno bool) (string, error) {
	if !serviceswitch.On(m, cfg, proxy.ServiceFunctions) {
		return "", errFunctionsOff
	}
	base, err := resolveFunctionsUpstreamURL(cfg, m, function, inProcessDeno)
	if err != nil {
		return "", err
	}
	return functionInvokeURL(base, function), nil
}
