// Command mcp is the project MCP service: a Streamable HTTP MCP server that is a
// pure OAuth resource server. It holds no project secret and no database: each
// project's own gateway verifies its tokens and serves its data. It serves one
// fixed project or, under header tenancy, every project Kong routes to it. It is
// its own program and does not run inside the gateway process.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcp/appmcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcp/platformmcp"
	"github.com/supatype/server/internal/memlimit"
	"github.com/supatype/server/internal/proxy"
)

func main() {
	memlimit.Apply()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		logrus.WithError(err).Fatal("mcp: stopped")
	}
}

// shutdownGrace lets the longest app MCP call finish, its request's arrival and its wait included, so a
// rollout does not cut off a write the agent is still waiting to hear about. The usage post comes after it,
// so a pod needs 35 seconds to stop, and a preStop wait on top of that.
const shutdownGrace = appmcp.BodyTime + proxy.AppMCPLineWait + mcpserver.DefaultUpstreamTimeout

// service is what build assembles: the handler, where it listens, and the usage reporter of a
// deployment that meters calls (nil for one that does not).
type service struct {
	handler http.Handler
	addr    string
	usage   *mcpserver.UsageReporter
}

func run(ctx context.Context) error {
	svc, err := build()
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: svc.addr, Handler: svc.handler, ReadHeaderTimeout: 5 * time.Second, ConnContext: bodybudget.KeepConn}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	if svc.usage != nil {
		go svc.usage.Run(ctx, mcpserver.UsageFlushInterval)
	}
	logrus.WithField("addr", svc.addr).Info("mcp: listening")

	select {
	case err = <-errc:
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		err = srv.Shutdown(shutdownCtx)
	}
	if svc.usage != nil {
		flushUsage(svc.usage)
	}
	return err
}

// flushUsage posts the counts not yet sent, so a restart loses none that the
// control plane could still take.
func flushUsage(usage *mcpserver.UsageReporter) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := usage.Flush(ctx); err != nil {
		logrus.WithError(err).Warn("mcp: usage not posted on shutdown")
	}
}

// build reads the environment and assembles the service of the tenancy it asks for. The platform
// MCP has its own settings and builds nothing of the project MCP, so a platform deployment never
// reads or checks a project setting.
func build() (service, error) {
	if config.MCPTenancy() == config.MCPTenancyPlatform {
		return buildPlatform()
	}
	return buildProject()
}

// buildPlatform is the platform MCP alone: /mcp, its metadata and /health. The project MCP and the
// app MCP are not mounted, so a platform deployment answers 404 for everything else. It holds no JWT
// secret and no database. Its data tools count each call on the platform surface, posted as the project
// MCP posts its own; the account tools touch no project and count nothing.
func buildPlatform() (service, error) {
	cfg, err := config.LoadPlatformMCP()
	if err != nil {
		return service{}, fmt.Errorf("load mcp settings: %w", err)
	}
	usage := mcpserver.NewUsageReporter(cfg.UsageURL, cfg.UsageToken.Reveal(), logrus.StandardLogger())
	h, err := platformmcp.Handler(platformmcp.Deps{
		Resource: cfg.Resource, Issuer: cfg.Issuer, ControlPlaneURL: cfg.ControlPlaneURL,
		ProofKey: cfg.ProofKey.Reveal(), Audit: mcpserver.LogAuditor{Log: logrus.StandardLogger()},
		MaxCallsPerAccount: cfg.MaxCallsPerAccount, MaxCallsPerProject: cfg.MaxCallsPerAccount, Usage: usage,
		Builder: cfg.BuilderEnabled,
	})
	if err != nil {
		return service{}, err
	}
	return service{handler: mcpserver.CORS(h), addr: cfg.Listen, usage: usage}, nil
}

// buildProject is the project MCP (Studio) and the app MCP, on one listener.
func buildProject() (service, error) {
	cfg, err := config.LoadMCP()
	if err != nil {
		return service{}, fmt.Errorf("load mcp settings: %w", err)
	}
	log := logrus.StandardLogger()
	usage := mcpserver.NewUsageReporter(cfg.UsageURL, cfg.UsageToken, log)
	// Data calls go to the project's gateway as the caller, through its Studio
	// proxy, so hooks, field masks and audits apply.
	paused := pausedChecker(cfg)
	keys := gatewayKeys(cfg)
	data := mcpserver.HTTPUpstream{Paused: paused, Keys: keys}
	verify := mcpserver.HTTPUpstream{Timeout: mcpserver.DefaultVerifyTimeout, MaxBody: mcpserver.DefaultVerifyMaxBody, Paused: paused, Keys: keys}
	studio, err := mcpserver.Handler(mcpserver.Deps{
		Tenancy:            tenancyOf(cfg),
		Verifier:           mcpserver.NewCachingVerifier(mcpserver.GatewayVerifier{Upstream: verify}, 0, nil),
		Schema:             mcpserver.GatewaySchemaSource{Upstream: data, Cache: mcpserver.NewModelsCache(0, nil)},
		Upstream:           data,
		Audit:              mcpserver.LogAuditor{Log: log},
		Usage:              usage,
		MaxConcurrentCalls: cfg.MaxConcurrentCalls,
	})
	if err != nil {
		return service{}, err
	}
	app, err := appHandler(cfg, verify, data, log, usage)
	return service{handler: combine(studio, app), addr: cfg.Listen, usage: usage}, err
}

// appHandler is the app MCP: the same tenancy, gateway upstreams, audit and usage as the Studio
// MCP, with its own per-user and per-project caps.
func appHandler(cfg *config.MCP, verify, data mcpserver.HTTPUpstream, log logrus.FieldLogger, usage mcpserver.SurfaceCounter) (http.Handler, error) {
	return appmcp.Handler(appmcp.Deps{
		Tenancy: appTenancy(tenancyOf(cfg), verify), Verify: verify, Data: waitingForATurn(data), Audit: mcpserver.LogAuditor{Log: log}, Usage: usage, Log: log,
		Keys: gatewayKeys(cfg),
		Limits: appmcp.Limits{
			PerUserInFlight: cfg.AppMaxCallsPerUser, PerUserPerMinute: cfg.AppCallsPerUserPerMinute,
			PerProjectInFlight: cfg.AppMaxCallsPerProject,
		},
		Ceilings: appmcp.Limits{
			PerUserInFlight: cfg.AppMaxCallsPerUserCeiling, PerUserPerMinute: cfg.AppCallsPerUserPerMinuteCeiling,
			PerProjectInFlight: cfg.AppMaxCallsPerProjectCeiling,
		},
		LineWait: proxy.AppMCPLineWait,
		Line:     appmcp.LineCaps{PerUser: cfg.AppLineMaxCallsPerUser, PerProject: cfg.AppLineMaxCallsPerProject},
	})
}

// waitingForATurn is the data upstream for app MCP calls: each may wait for its turn at the gateway before
// it starts, so it is given that long on top of what the work may take. A shorter timeout would drop a call
// that waited while its write was still running.
func waitingForATurn(data mcpserver.HTTPUpstream) mcpserver.HTTPUpstream {
	if data.Timeout <= 0 {
		data.Timeout = mcpserver.DefaultUpstreamTimeout
	}
	data.Timeout += proxy.AppMCPLineWait
	return data
}

// combine serves both surfaces from one listener: the app MCP at /mcp/v1 with its metadata, and
// everything else (the Studio MCP at /mcp, its metadata and /health) by the Studio handler. CORS is
// the same on both, so a browser-based client can reach either.
func combine(studio, app http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(appmcp.Path, app)
	mux.Handle(appmcp.MetadataPath, app)
	mux.Handle(appmcp.MetadataPath+"/{$}", app)
	mux.Handle("/", studio)
	return mcpserver.CORS(mux)
}

// pausedChecker is the control plane's status check, for Cloud (header tenancy)
// where projects pause. Without it, or on self-host, a refused gateway is only
// ever reported as unreachable. A nil interface, not a typed nil, so the
// upstream can tell.
func pausedChecker(cfg *config.MCP) mcpserver.PausedChecker {
	if cfg.Tenancy != config.MCPTenancyHeader || cfg.StatusURLTemplate == "" {
		return nil
	}
	return &mcpserver.ControlPlaneStatus{URLTemplate: cfg.StatusURLTemplate, Token: cfg.UsageToken}
}

// gatewayKeys is how every gateway call is proved: one key for a fixed project, or each tenant's
// key derived from the master under header tenancy.
func gatewayKeys(cfg *config.MCP) mcpserver.GatewayKeys {
	if cfg.Tenancy == config.MCPTenancyHeader {
		return mcpserver.NewDerivedGatewayKeys(cfg.GatewayMasterBytes, 0)
	}
	return mcpserver.FixedGatewayKey(cfg.GatewayKey.Reveal())
}

func tenancyOf(cfg *config.MCP) mcpserver.Tenancy {
	if cfg.Tenancy == config.MCPTenancyHeader {
		return mcpserver.HeaderTenancy{OriginTemplate: cfg.OriginTemplate, GatewayTemplate: cfg.GatewayURLTemplate}
	}
	return mcpserver.FixedTenancy{
		Tenant: mcpserver.Tenant(cfg.ProjectRef), Origin: cfg.PublicURL, Gateway: cfg.GatewayURL, Hosts: cfg.AllowedOrigins,
	}
}

// appTenancy is the tenancy for the app MCP. Under header tenancy a project's custom domains have no
// source in this service's configuration, so the project's gateway is asked for them
// (GET /app-mcp/origins) for a request that did not arrive on the platform host. Fixed tenancy
// already has them from its configuration.
func appTenancy(t mcpserver.Tenancy, verify mcpserver.Upstream) mcpserver.Tenancy {
	if h, ok := t.(mcpserver.HeaderTenancy); ok {
		h.RequestHosts = appmcp.OriginsSource(verify, nil)
		return h
	}
	return t
}
