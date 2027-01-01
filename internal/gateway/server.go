// Package server exposes the full supatype-server HTTP surface (auth, admin,
// rest, graphql, storage, functions, realtime, studio, platform) as an
// importable handler so it can be embedded in-process by other binaries
// (e.g. the Supatype Cloud metering/liveness gateway) without re-implementing
// the bootstrap or adding a network hop.
//
// New performs the same bootstrap that `supatype-server serve` does, minus the
// listener/TLS/graceful-shutdown loop (which the caller owns). Stock binary
// behaviour is preserved: cmd/serve_cmd.go calls New and then runs the
// unchanged listen loop, so routes and authCfg handling are identical.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/auth"
	"github.com/supatype/server/internal/auth/apiworker"
	"github.com/supatype/server/internal/auth/mailer/templatemailer"
	"github.com/supatype/server/internal/auth/provider"
	smsprovider "github.com/supatype/server/internal/auth/sms_provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/corsorigins"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/deno"
	"github.com/supatype/server/internal/integrations"
	"github.com/supatype/server/internal/observability"
	"github.com/supatype/server/internal/outerhealth"
	"github.com/supatype/server/internal/platform"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/publicenv"
	"github.com/supatype/server/internal/reloader"
	"github.com/supatype/server/internal/security"
	"github.com/supatype/server/internal/sessioncheck"
	"github.com/supatype/server/internal/site"
	"github.com/supatype/server/internal/utilities"
)

// ConfigFile and WatchDir mirror the `-c` / `-d` CLI flags. The stock binary
// sets these from cobra before calling New; embedders (cloud gateway) leave
// them empty to load configuration from the environment only.
var (
	ConfigFile = ""
	WatchDir   = ""
)

// getwd is os.Getwd, swapped in tests. A process whose working directory has
// been removed cannot name it, and the .env files found relative to it are then
// simply not there, which is a debug line, not a reason to refuse to start.
var getwd = os.Getwd

// New builds the full supatype-server outer handler and starts its background
// workers (apiworker + optional authCfg reloader), which stop when ctx is
// cancelled. The returned drain func waits for those workers and releases
// resources (Deno subprocess, keyspace, database); call it after cancelling ctx.
//
// New does not bind a listener or configure TLS; the caller serves the
// returned handler however it likes (stock binary: cmd/serve_cmd.go; cloud:
// the metering gateway on :9999).
func New(ctx context.Context) (http.Handler, func(), error) {
	handler, _, drain, err := NewWithApp(ctx)
	return handler, drain, err
}

// NewWithApp is New plus the app listener's handler: the project's static site and public env, to be
// served on SUPATYPE_APP_ADDR. The handler is nil when no app address is set. Its syncer runs until ctx
// ends, and drain waits for it.
func NewWithApp(ctx context.Context) (http.Handler, http.Handler, func(), error) {
	// Taken before the directory is read, so that a change made before the reloader
	// is watching is not lost.
	baseline := reloader.TakeBaseline(ctx, WatchDir)
	if err := conf.LoadEnvFiles(ConfigFile, WatchDir); err != nil {
		var dirErr *conf.DirectoryError
		if !errors.As(err, &dirErr) {
			return nil, nil, nil, fmt.Errorf("unable to load authCfg: %w", err)
		}
		logrus.WithError(err).Error("unable to load authCfg from watch dir")
	}

	// After the config files have been read into the environment, because a
	// stale name is just as stale coming from a file, and before anything is
	// decoded from it: a deployment that still sets the JWT secret under the old
	// prefix has no JWT secret at all, and the error it would otherwise get names
	// some unrelated key that happened to be checked first.
	if err := config.Preflight(config.OSEnv{}); err != nil {
		return nil, nil, nil, err
	}
	for _, warning := range config.RemovedWarnings(config.OSEnv{}) {
		logrus.Warn(warning)
	}

	authCfg, err := loadAuthConfig(observability.ConfigureLogging)
	if err != nil {
		return nil, nil, nil, err
	}

	// Include serve ctx which carries cancelation signals so DialContext does
	// not hang indefinitely at startup.
	//
	// Retried while the database is merely unreachable. Returning the error here exits the binary,
	// which was survivable only because the Compose `db` healthcheck held the container back until
	// Postgres answered. A stack pointed at an external database has no such container, and no
	// healthcheck ever covered a database that restarts later. A wrong password or a missing database
	// still fails immediately; see internal/auth/storage/dial_retry.go for where that line sits.
	db, err := storage.DialWithRetry(ctx, func(ctx context.Context) (*storage.Connection, error) {
		return storage.DialContext(ctx, authCfg)
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error opening database: %w", err)
	}

	// Add the serve context to the db, this is so during the shutdown sequence
	// the DB will be available while connections drain.
	db = db.WithContext(ctx)

	// The workers started below stop on this context. A setup step that fails after some have started
	// cancels it and waits for them before releasing what they read, as drain does at shutdown.
	ctx, stopWorkers := context.WithCancel(ctx)

	var (
		wg sync.WaitGroup
		dm *deno.Manager
	)
	// Never nil, so every consumer and both shutdown paths can use it without
	// asking whether a cache exists.
	var resources *data.Resources
	// Nil everywhere except a hosted tenant pod. Declared here because the drain
	// closure below is built before it is assigned, and a nil Gateway closes and
	// wraps as a no-op.
	var tenantGateway *platform.Gateway

	// fail releases what has been acquired so far and returns the bootstrap error.
	fail := func(err error) (http.Handler, http.Handler, func(), error) {
		stopWorkers()
		wg.Wait()
		stopDenoWorker(dm)
		_ = resources.Close()
		_ = db.Close()
		return nil, nil, nil, err
	}

	mrCache := templatemailer.NewCache()
	limiterOpts := auth.NewLimiterOptions(authCfg)
	trustedKeys := trustedtoken.NewKeyCache(nil, nil)
	// The integrations service needs the live manifest, which is loaded later, so the sign-in hook is
	// made now and bound to the service once it exists.
	signInKeys := integrations.NewSignIn()
	trustedSignIn := auth.TrustedSignIn{Keys: trustedKeys, Obtainer: signInKeys, Issuers: signInKeys}
	initialAPI := auth.NewAPIWithVersion(
		authCfg, db, utilities.Version,
		limiterOpts,
		auth.WithTrustedSignIn(trustedSignIn),
		auth.WithMailer(templatemailer.FromConfig(authCfg, mrCache)),
	)
	logrus.WithField("version", initialAPI.Version()).Info("auth API initialised")

	ah := reloader.NewAtomicHandler(initialAPI)

	// ── supatype-server outer layer ───────────────────────────────────────────
	// Load `.env` / `.env.local` from --authCfg dir, cwd, then manifest project root (A22).
	if cwd, err := getwd(); err == nil {
		if err := config.LoadDotEnvForServe(cwd, ConfigFile); err != nil {
			logrus.WithError(err).Warn("serve: .env load failed")
		}
	} else {
		logrus.WithError(err).Debug("serve: getwd failed; skipping .env")
	}

	srvCfg, err := config.Load()
	if err != nil {
		return fail(fmt.Errorf("serve: failed to load server authCfg: %w", err))
	}
	configureOuterAccessLogging(srvCfg.OuterLogLevel)
	// The structured logger used to read LOG_LEVEL at package initialisation.
	// It is set from configuration here instead, before the listener opens.
	observability.SetStructuredLevel(srvCfg.LogLevel)
	// Timeouts that used to be parsed from the environment in package inits,
	// before configuration existed and with log.Fatalf as the error path.
	provider.SetHTTPTimeout(authCfg.InternalHTTPTimeout)
	smsprovider.SetHTTPTimeout(authCfg.InternalHTTPTimeout)
	security.SetHTTPTimeout(authCfg.Security.Captcha.Timeout)
	if strings.TrimSpace(srvCfg.Mode) == "managed" {
		if err := validateTenantSigning(srvCfg); err != nil {
			return fail(fmt.Errorf("serve: %w", err))
		}
	}
	if err := ValidateAppListener(srvCfg); err != nil {
		return fail(fmt.Errorf("serve: %w", err))
	}
	if strings.TrimSpace(srvCfg.Mode) != "dev" && strings.TrimSpace(srvCfg.ServiceRoleKey) == "" {
		return fail(errors.New("serve: SUPATYPE_SERVICE_ROLE_KEY must be set when SUPATYPE_MODE is not dev"))
	}

	manifest, manifestStamp, err := proxy.LoadStamped(srvCfg.ManifestPath)
	if err != nil {
		return fail(fmt.Errorf("serve: failed to load route manifest: %w", err))
	}

	ref := strings.TrimSpace(srvCfg.ManagedProjectRef)
	managed := strings.TrimSpace(srvCfg.Mode) == "managed"

	// Every connection this process holds, acquired and released in one place.
	var resErr error
	resources, resErr = data.Open(ctx, srvCfg)
	if resErr != nil {
		return fail(resErr)
	}
	// Before the drain, so the server replacing this one can log in while requests here finish.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		resources.ReleaseIdle()
	}()
	// The platform keyspace, not the project one: the route manifest and the MAU
	// day-sets are written centrally, and reading them from a project's own
	// keyspace would find nothing and serve file defaults to a configured tenant.
	ksPlatform := resources.PlatformCache()

	mergeFromKeyspace := managed && ksPlatform.Available() && ref != ""
	perTenantManifest := managed && ksPlatform.Available() && ref == ""

	live := newLiveManifests(manifest)

	// Content rebuilds: counts committed changes into requests to the build target and sends them. Where
	// it cannot run the service says why and only waits. Stops with ctx; drain waits for it.
	rebuilds := newSiteRebuildService(srvCfg, live.Served, perTenantManifest)
	wg.Add(1)
	go func() {
		defer wg.Done()
		rebuilds.Run(ctx)
	}()

	// Schema-declared webhooks: durable delivery rows and a leader sender. Built before the change-log
	// listener so the listener can enqueue before it moves the replication slot.
	webhookSender := newWebhooksService(srvCfg, live.Served, perTenantManifest)
	wg.Add(1)
	go func() {
		defer wg.Done()
		webhookSender.Run(ctx)
	}()

	// Email designs and the send queue: off until the manifest declares emails, then opened while the
	// server runs. Built before the change-log listener, as webhooks are.
	emails := newEmailsService(srvCfg, live.Served, perTenantManifest)
	outbox := newEmailOutbox(srvCfg, live.Served, emails, perTenantManifest, publicenv.PublicURL(srvCfg.SupatypeURL, authCfg.API.ExternalURL))
	outbox.UseAccount(emailAccount(authCfg))
	// The queue uses the designs' database connections, so they close after it has stopped.
	outboxDone := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer emails.Close()
		emails.Run(ctx)
		<-ctx.Done()
		<-outboxDone
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(outboxDone)
		outbox.Run(ctx)
	}()

	var appHandler http.Handler
	var siteStatus func() site.Status
	if strings.TrimSpace(srvCfg.AppAddr) != "" {
		syncer, err := newSiteSyncer(srvCfg, live, withRebuildDeployed(rebuilds))
		if err != nil {
			return fail(fmt.Errorf("serve: site: %w", err))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			syncer.Run(ctx)
		}()
		siteStatus = syncer.Status
		appHandler = NewAppHandler(srvCfg, syncer.Handler(), WithAPIExternalURL(authCfg.API.ExternalURL),
			WithAppMCPHosts(authCfg.OAuthServer.AllowedResources),
			WithManifestFor(func(*http.Request) *proxy.RouteManifest {
				// Never the request: a visitor to the public host chooses its headers.
				return live.For(nil)
			}))
	}
	if perTenantManifest {
		live.tenant = keyspace.NewTenantManifestCache(ksPlatform, 0, live.Base)
		logrus.Info("serve: per-tenant route manifests from the keyspace (SUPATYPE_MANAGED_PROJECT_REF unset)")
	}
	if mergeFromKeyspace {
		live.merge = func(ctx context.Context, fileM *proxy.RouteManifest) (*proxy.RouteManifest, error) {
			return keyspace.LoadMergedManagedManifest(ctx, ksPlatform, ref, fileM)
		}
		live.Reapply(manifest)
		logrus.WithField("project_ref", ref).Info("serve: route manifest merged from the keyspace")
		// A project gateway has no manifest file to watch, so what the control plane writes after this
		// point (a function deploy, a tier change) reaches it only through the keyspace.
		go live.refreshOnChange(ctx, ksPlatform, ksPlatform.Layout().Tenant(ref, keyspace.ChannelConfigChanged), defaultRefreshTiming)
	}

	if watchErr := proxy.Watch(srvCfg.ManifestPath, manifestStamp, live.ReloadFrom); watchErr != nil {
		logrus.WithError(watchErr).Debug("serve: manifest file events unavailable, polling for changes instead")
	}

	// What follows the manifest in the database: the row cache registrations, and the policy picture the
	// response cache invalidates by. Nil on the shared multi-tenant gateway, which has no tenant database.
	lifecycle := newRowCacheLifecycle(srvCfg, resources, live, perTenantManifest)
	if lifecycle != nil {
		lifecycle.Start(ctx, &wg)
	}

	// Start Deno edge functions subprocess when no external worker URL is configured.
	// The functions admin API still mounts when DenoFunctionsDir is set (Studio list).
	workerURL := strings.TrimSpace(srvCfg.FunctionsWorkerURL)
	if workerURL != "" {
		logrus.WithField("url", workerURL).Info("serve: using external functions worker (in-process Deno disabled)")
		if strings.TrimSpace(srvCfg.WorkerSecret) == "" {
			logrus.Warn("serve: SUPATYPE_WORKER_SECRET is not set: the functions worker refuses hooks, its log tail and its function list")
		}
	}
	if dm = denoSupervisor(srvCfg, authCfg.API.ExternalURL); dm != nil {
		startDenoWorker(ctx, dm)
	}

	denoBaseStr := denoBaseURL(srvCfg, workerURL, dm)

	// After hooks from the change log, on a pool of its own. Stops with ctx; drain waits for it.
	afterHooks := newAfterHookListener(srvCfg, live.Served, dm != nil, perTenantManifest, withRebuildFold(rebuilds), withWebhookFold(webhookSender), withEmailFold(outbox))
	if afterHooks != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			afterHooks.Run(ctx)
			// Run can return early, and replays still use the dead-letter pool then, so it is
			// released only once the server is stopping.
			<-ctx.Done()
			afterHooks.Close()
		}()
	}

	// Integrations: migrates its tables and then serves. A check that fails turns it off and answers
	// 503 on its routes; only a database encryption setting it cannot use stops the server, as one the
	// auth side cannot use does. Stops with ctx; drain waits for it.
	integ, err := newIntegrationsService(srvCfg, authCfg.Security.DBEncryption, publicenv.PublicURL(srvCfg.SupatypeURL, authCfg.API.ExternalURL), live.Served, dm != nil, perTenantManifest)
	if err != nil {
		return fail(fmt.Errorf("serve: %w", err))
	}
	signInKeys.Bind(integ)
	wg.Add(1)
	go func() {
		defer wg.Done()
		integ.Run(ctx)
	}()

	// Timed jobs: the leader replica calls each due job's function. Where they cannot run the service
	// says why and only waits. Stops with ctx; drain waits for it.
	sched := newSchedulesService(srvCfg, live.Served, dm != nil, perTenantManifest)
	wg.Add(1)
	go func() {
		defer wg.Done()
		sched.Run(ctx)
	}()

	healthProbes := func() outerhealth.ProbeConfig {
		pc := outerhealth.ProbeConfigFrom(srvCfg, live.File(), denoBaseStr)
		pc.SelfBaseURL = outerhealth.SelfBaseURLForRealtimeProbe(
			srvCfg.HealthSelfBaseURL,
			srvCfg.Mode,
			srvCfg.TLSDomain,
			authCfg.API.Host,
			authCfg.API.Port,
		)
		if afterHooks != nil {
			pc.AfterHooks = afterHooks.Status
		}
		pc.Site = siteStatus
		return pc
	}

	// Always mounted: it reads the live settings and answers 404 while the hook is off.
	sendEmailHook := newSendEmailHookReceiver(ah)

	// The CORS policy: the site URL and what is configured, and a list saved from Studio kept in the
	// auth schema on the auth service's own connection, so every replica and every restart read the
	// same one.
	corsPolicy := DefaultCORSPolicy(srvCfg, corsorigins.DBStore{DB: db}, authCfg.SiteURL)
	outerOpts := append([]DepsOption{
		WithCORSPolicy(corsPolicy), WithAfterHookListener(afterHooks), WithIntegrations(integ), WithSchedules(sched), WithWebhooks(webhookSender), WithEmails(emails, outbox), WithSiteRebuilds(rebuilds), WithAPIExternalURL(authCfg.API.ExternalURL), WithSiteURL(authCfg.SiteURL),
		WithSessionCheck(sessioncheck.New(sessioncheck.DBStore{DB: db}, authCfg.Sessions, time.Now)),
		WithAppMCP(DBMCPKeyStore{DB: db}, authCfg.JWT.Issuer), WithAppMCPHosts(authCfg.OAuthServer.AllowedResources),
		WithConsentCaptcha(func() *conf.CaptchaConfiguration { return &authCfg.Security.Captcha }),
	}, lifecycleOptions(lifecycle)...)
	outerMux := buildOuterMux(srvCfg, live.For, healthProbes, ah, dm, utilities.Version, resources, sendEmailHook, outerOpts...)

	// ── background workers (stop on ctx cancel; drained by the returned func) ──
	wrkLog := logrus.WithField("component", "apiworker")
	wrk := apiworker.New(authCfg, mrCache, db, wrkLog)
	wg.Add(1)
	go func() {
		defer wg.Done()

		var err error
		defer func() {
			logFn := wrkLog.Info
			if err != nil {
				logFn = wrkLog.WithError(err).Error
			}
			logFn("background apiworker is exiting")
		}()

		// Work exits when ctx is done as in-flight requests do not depend
		// on it. If they do in the future this should be baseCtx instead.
		err = wrk.Work(ctx)
	}()

	if WatchDir != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()

			rc := authCfg.Reloading
			le := logrus.WithFields(logrus.Fields{
				"component":             "reloader",
				"notify_enabled":        rc.NotifyEnabled,
				"poller_enabled":        rc.PollerEnabled,
				"poller_interval":       rc.PollerInterval.String(),
				"signal_enabled":        rc.SignalEnabled,
				"signal_number":         rc.SignalNumber,
				"grace_period_duration": rc.GracePeriodInterval.String(),
			})
			le.Info("starting configuration reloader")

			var err error
			defer func() {
				exitFn := le.Info
				if err != nil {
					exitFn = le.WithError(err).Error
				}
				exitFn("authCfg reloader is exiting")
			}()

			reload := &apiReloader{
				handler:   ah,
				worker:    wrk,
				db:        db,
				templates: mrCache,
				limiters:  limiterOpts,
				signIn:    trustedSignIn,
				// Connection keys seal with the same settings as the auth half, so they follow each
				// reload too: encryption switched on while the server runs reaches both at once.
				encryption: integ.FollowEncryption,
				mail:       func(cfg *conf.GlobalConfiguration) { outbox.UseAccount(emailAccount(cfg)) },
			}

			rl := reloader.NewReloader(rc, WatchDir)
			rl.Since(baseline)
			if err = rl.Watch(ctx, reload.Apply); err != nil {
				le.WithError(err).Error("authCfg reloader is exiting")
			}
		}()
	}

	drain := func() {
		// Workers stop on ctx cancellation; wait for them before releasing
		// resources they use (db, keyspace, deno subprocess).
		stopWorkers()
		wg.Wait()
		stopDenoWorker(dm)
		tenantGateway.Close()
		_ = resources.Close()
		_ = db.Close()
	}

	tenantGateway = platform.New(srvCfg, ksPlatform)
	handler := forwardingFront(authCfg)(tenantGateway.Wrap(outerMux))
	return handler, appHandler, drain, nil
}

// loadAuthConfig decodes the auth configuration from the environment and sets up logging
// from it. "supatype-server serve" comes straight here, without the root command's
// loadGlobalConfig, so without this LOG_LEVEL, LOG_FILE and LOG_FIELDS were never applied on
// that path. ConfigureLogging runs once per process, so the root command's own call wins
// where it ran first.
//
// configureLogging applies the logging settings: observability.ConfigureLogging, which a test,
// where it has run once already for the process, replaces with one that fails.
func loadAuthConfig(configureLogging func(*conf.LoggingConfig) error) (*conf.GlobalConfiguration, error) {
	authCfg, err := conf.LoadGlobalFromEnv()
	if err != nil {
		return nil, fmt.Errorf("unable to load authCfg: %w", err)
	}
	if err := configureLogging(&authCfg.Logging); err != nil {
		logrus.WithError(err).Error("unable to configure logging")
	}
	return authCfg, nil
}
