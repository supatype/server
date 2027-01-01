// Package integrations serves what the manifest's integration definitions describe: signed inbound
// events, held connection keys, erasure and the sync of outside rows into model tables.
//
// This file is the shell every part plugs into. It decides when the whole feature is unavailable
// (503), so a part never has to. Only the event replay route is still a stub, answering 501 until
// item S7 replaces it.
package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/events"
	"github.com/supatype/server/internal/integrations/netguard"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/serverdb"
	"github.com/supatype/server/internal/utilities"
)

// Deps is everything the service needs from the gateway.
type Deps struct {
	// Manifest returns the manifest being served right now. It is read at the start of every unit of
	// work and never held, so a reload or an overlay change is seen on the next one.
	Manifest func() *proxy.RouteManifest
	// DSN is the server's SQL login (config.SQLDSN). Empty leaves the feature off.
	DSN string
	// ServiceRoleKey returns the project's service role key, for the routes that require it.
	ServiceRoleKey func() string
	// Schema is the Postgres schema the model tables live in (config SQLSchema). Empty means public.
	Schema string
	// PerTenant is true when one process answers for many projects. One service cannot follow many
	// databases, so the feature is off there, as it is for the after-hook listener.
	PerTenant bool
	// EventRetention and FailedEventRetention are how long done and dead events are kept.
	EventRetention       time.Duration
	FailedEventRetention time.Duration
	// Secrets reads definition secrets. Nil means the environment (spec.EnvSecrets).
	Secrets spec.Secrets
	// Cipher opens and seals stored connection keys. Nil means encryption off: plain stored values
	// still open, and a wrapped one answers 503 encryption_key_missing.
	Cipher *connections.Cipher
	// Connected says whether a tenant has a stored connection. Nil means the service's own stored
	// connections (Service.Has), so an unsigned event tenant is accepted only once the feature is
	// ready and the tenant has a connection that was not removed.
	Connected events.Connected
	// Now is the clock the retry pacing reads. Nil means time.Now; tests move it.
	Now func() time.Time
	// RenewEvery is how often stored keys are checked for renewal. Zero means DefaultRenewEvery.
	RenewEvery time.Duration
	// Hooks runs the hook functions an integration's transform and handlers name. Nil means none can
	// run: an event that needs one fails and is retried until one is wired in.
	Hooks eventsync.HookCaller
	// LongHooks runs the setup and catch-up hooks of a connection, which call the outside service many
	// times and so need longer than a hook for one event. Nil means none can run.
	LongHooks eventsync.HookCaller
	// PublicURL is the project's public API address, where outside services send their events.
	PublicURL string
	// Actor names the Studio user a request acts for. Nil means no request names one.
	Actor func(*http.Request) string
	// NonProduction is true on a staging or preview deployment. A connection's setup hook is told.
	NonProduction bool
	// EventEvery is how often the event worker looks for due events. Zero means DefaultEventEvery.
	EventEvery time.Duration
	// PurgeEvery is how often the leader deletes events past their retention. Zero means
	// DefaultPurgeEvery.
	PurgeEvery time.Duration
	// SyncEvery is how often the leader looks for first copies that are due. Zero means
	// DefaultSyncEvery.
	SyncEvery time.Duration
	// AllowPrivateAddresses turns off the address guard on every outbound call to an integration's
	// service (decision 24). False, the default, refuses private, loopback and link-local addresses.
	AllowPrivateAddresses bool
}

const (
	// callTimeout bounds one outbound call that goes through the pacing client.
	callTimeout = 30 * time.Second
	// keyCallTimeout bounds a call that obtains, renews or swaps a key.
	keyCallTimeout = 15 * time.Second
)

// DefaultRenewEvery is how often the renewal pass runs. A key is renewed ten minutes or more before
// it expires, so a minute is fine grained enough and light: one indexed query per integration.
const DefaultRenewEvery = time.Minute

// DefaultEventEvery is how often the event worker claims a batch: the contract's one second ticker.
const DefaultEventEvery = time.Second

// DefaultPurgeEvery is how often the leader looks for events past their retention.
const DefaultPurgeEvery = 10 * time.Minute

// eventWorker is what the event ticker calls. eventsync.Processor is the real one.
type eventWorker interface {
	RunOnce(ctx context.Context) (int, error)
	Purge(ctx context.Context, done, dead time.Duration) (int64, bool, error)
}

// Availability says whether the routes can answer. Only Ready lets a request through to a handler.
type Availability int32

const (
	// Starting is the state before Run has finished its checks.
	Starting Availability = iota
	// Ready means the schema is migrated and the routes serve.
	Ready
	// Unavailable means the feature is off for a reason Reason() gives. The server itself runs on.
	Unavailable
)

// Service is the integrations feature of one server process.
type Service struct {
	deps Deps
	log  *logrus.Entry

	mu         sync.Mutex
	state      Availability
	reason     string
	loggedHash string
	store      *store.Store
	resetConn  func(ctx context.Context, integration, tenant string) (bool, error)
	manager    *connections.Manager
	worker     eventWorker
	syncer     syncWorker
	scheduler  eventsync.CopyScheduler
	pacer      *pacing.Client

	// syncWake makes the sync loop look for due work at once, see wakeSync.
	syncWake chan struct{}

	// The Set built from the manifest builtFor, see Set. Guarded by setMu, which is taken before mu.
	setMu    sync.Mutex
	built    *spec.Set
	builtFor *proxy.RouteManifest

	// Retry bookkeeping, see retry.go. All of it is guarded by mu.
	ctx         context.Context
	attempt     func(context.Context) bool
	recoverable bool
	attempting  bool
	lastAttempt time.Time
	lastFailLog time.Time
}

// New builds the service. It does nothing until Run, and its routes answer 503 until Run is ready.
func New(deps Deps) *Service {
	if deps.Manifest == nil {
		deps.Manifest = func() *proxy.RouteManifest { return nil }
	}
	if deps.Secrets == nil {
		deps.Secrets = spec.EnvSecrets()
	}
	deps.RenewEvery = orDefault(deps.RenewEvery, DefaultRenewEvery)
	deps.EventEvery = orDefault(deps.EventEvery, DefaultEventEvery)
	deps.PurgeEvery = orDefault(deps.PurgeEvery, DefaultPurgeEvery)
	deps.SyncEvery = orDefault(deps.SyncEvery, DefaultSyncEvery)
	deps.EventRetention = orDefault(deps.EventRetention, config.DefaultIntegrationsEventRetention)
	deps.FailedEventRetention = orDefault(deps.FailedEventRetention, config.DefaultIntegrationsFailedEventRetention)
	if deps.Actor == nil {
		deps.Actor = func(*http.Request) string { return "" }
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Cipher == nil {
		// Encryption off: cannot fail, there is no key to refuse.
		deps.Cipher, _ = connections.NewCipher("", "", nil)
	}
	s := &Service{deps: deps, log: logrus.WithField("component", "integrations"), ctx: context.Background(), syncWake: make(chan struct{}, 1)}
	s.attempt = s.prepare
	if s.deps.Connected == nil {
		s.deps.Connected = s
	}
	return s
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

// State reports the availability and, when unavailable, why.
func (s *Service) State() (Availability, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.reason
}

func (s *Service) setState(a Availability, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reason = reason
	s.state = a
}

// Run checks the database, migrates the tables and then serves until ctx ends. A failure of any
// check turns the feature off and logs it; it never stops the server. Later items add their
// tickers here.
//
// The renewal ticker runs for the life of ctx whether or not the feature came up. While it is off
// (schema missing, database down) a tick does nothing; when a request brings the feature up later
// (see retry.go) the next tick starts renewing.
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.lastAttempt = s.deps.Now()
	s.mu.Unlock()
	if s.attempt(ctx) {
		s.Set()
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.eventLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		s.syncLoop(ctx)
	}()
	s.renewLoop(ctx)
	wg.Wait()
	s.mu.Lock()
	st := s.store
	s.mu.Unlock()
	st.Close()
}

// prepare reports whether the feature came up ready.
func (s *Service) prepare(ctx context.Context) bool {
	switch {
	case s.deps.PerTenant:
		s.disable("per-tenant manifests: one process cannot follow many project databases", false)
		return false
	case s.deps.DSN == "":
		s.disable("no database DSN", false)
		return false
	}
	st, err := store.Open(ctx, s.deps.DSN)
	if err != nil {
		s.disable("cannot open the database: "+err.Error(), true)
		return false
	}
	if err := st.Migrate(ctx); err != nil {
		st.Close()
		s.disableForMigration(err)
		return false
	}
	manager := s.buildManager(st)
	pacer := pacing.NewClient(manager, s.Set, s.guardedClient())
	syncer := s.buildSyncer(st, pacer)
	manager.WithOnConnected(func(ctx context.Context, integration, tenant string) {
		syncer.OnNewTenant(ctx, integration, tenant)
		s.wakeSync()
	})
	s.mu.Lock()
	s.store = st
	s.resetConn = st.ResetConnection
	s.manager = manager
	s.pacer = pacer
	s.worker = s.buildWorker(st, pacer)
	s.syncer = syncer
	s.scheduler = syncer
	s.mu.Unlock()
	s.setState(Ready, "")
	s.log.Info("integrations ready")
	return true
}

// buildManager makes the connection manager over a store. Without a configured cipher encryption is
// off: keys already stored can be read, and none can be written.
func (s *Service) buildManager(st connections.Store) *connections.Manager {
	return connections.NewManager(st, s.deps.Cipher, s.Set, s.deps.Secrets).
		WithHTTPClient(netguard.Client(keyCallTimeout, s.deps.AllowPrivateAddresses))
}

// guardedClient is the client for every call that goes through the pacing client (refetch, session
// lookup, first copy, nightly changes, sweep). Its transport refuses non-public addresses unless
// the self-host setting turned the guard off, and it never follows a redirect because the call
// carries a connection key.
func (s *Service) guardedClient() *http.Client {
	return netguard.Client(callTimeout, s.deps.AllowPrivateAddresses)
}

// Connections is the connection manager, nil until the feature is ready. Other parts take it once
// they are ready to serve (the key hand-out, the sign-in's first sight of a tenant).
func (s *Service) Connections() *connections.Manager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.manager
}

// renewLoop runs the renewal pass on a ticker until ctx ends.
func (s *Service) renewLoop(ctx context.Context) {
	t := time.NewTicker(s.deps.RenewEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.renewTick(ctx)
		}
	}
}

// renewTick is one renewal pass. It does nothing while the feature is not ready. Failures are logged
// as a fact only: the cause can name an integration and a status but never a key.
func (s *Service) renewTick(ctx context.Context) {
	s.mu.Lock()
	manager, state := s.manager, s.state
	s.mu.Unlock()
	if state != Ready || manager == nil {
		return
	}
	if _, err := manager.RenewDue(ctx); err != nil && ctx.Err() == nil {
		s.log.WithError(err).Error("connection renewal pass failed")
	}
}

func (s *Service) disableForMigration(err error) {
	if serverdb.IsSchemaMissing(err) {
		msg := serverdb.MissingSchemaMessage(store.Schema)
		s.setOff(msg, true)
		if s.shouldLogFailure() {
			s.log.WithError(err).Error("INTEGRATIONS ARE OFF: " + msg +
				". The server keeps running and every integration route answers 503 integrations_unavailable;" +
				" the next integration request after a minute checks again")
		}
		return
	}
	s.disable("migration failed: "+err.Error(), true)
}

// disable turns the feature off. recoverable says the cause can clear without a config change, so a
// later request may try again (see retry.go).
func (s *Service) disable(reason string, recoverable bool) {
	s.setOff(reason, recoverable)
	if !recoverable {
		s.log.Info("integrations are off: " + reason)
		return
	}
	if s.shouldLogFailure() {
		s.log.Error("INTEGRATIONS ARE OFF: " + reason)
	}
}

// FollowEncryption switches the connection keys to the database encryption settings the
// configuration reloader just loaded, so switching encryption on reaches this half of the server as
// it reaches the auth half, with no restart. A set it cannot use is refused and the current one kept.
func (s *Service) FollowEncryption(cfg conf.DatabaseEncryptionConfiguration) error {
	return s.deps.Cipher.Follow(cfg)
}

// Set is the validated view of the manifest being served. It is built once per manifest the server
// serves: a request reads the manifest pointer, and only a different one (a reload or an overlay
// change installs a new manifest, it never edits one) is validated again. The Set is read-only to
// every caller. Problems are logged once per distinct manifest content, so a poll that reads the same
// manifest again stays quiet.
func (s *Service) Set() *spec.Set {
	m := s.deps.Manifest()
	if m == nil {
		return &spec.Set{}
	}
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.builtFor == m {
		return s.built
	}
	set, errs := spec.FromManifest(m.Integrations, m.Sources, m.Erasure)
	if len(errs) > 0 && s.firstSighting(m) {
		for _, err := range errs {
			s.log.WithError(err).Error("integration definition left out")
		}
	}
	s.built, s.builtFor = set, m
	return set
}

// firstSighting reports whether this manifest's integration maps differ from the last one logged.
func (s *Service) firstSighting(m *proxy.RouteManifest) bool {
	raw, err := json.Marshal(struct {
		Integrations map[string]spec.Integration
		Sources      map[string]spec.Source
		Erasure      map[string]spec.Erasure
	}{m.Integrations, m.Sources, m.Erasure})
	if err != nil {
		return true
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if hash == s.loggedHash {
		return false
	}
	s.loggedHash = hash
	return true
}

// Handler serves every route of the feature. Mount it at /events/v1, /integrations/v1 and
// /erasure/v1 without stripping the prefix.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events/v1/{integration}", s.eventsRoute())
	mux.HandleFunc("POST /integrations/v1/connections/{integration}/key", s.handout)
	mux.HandleFunc("POST /integrations/v1/connections/{integration}/reset", s.resetConnection)
	connection := s.pasted(func(p *connections.PastedRoutes) http.HandlerFunc { return p.ServeHTTP })
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		mux.HandleFunc(method+" /integrations/v1/connections/{integration}", connection)
	}
	mux.HandleFunc("PUT /integrations/v1/connections/{integration}/site-address",
		s.pasted(func(p *connections.PastedRoutes) http.HandlerFunc { return p.SetSiteAddress }))
	mux.HandleFunc("GET /integrations/v1/connections",
		s.pasted(func(p *connections.PastedRoutes) http.HandlerFunc { return p.List }))
	mux.HandleFunc("POST /integrations/v1/connections/{integration}/catch-up",
		s.pasted(func(p *connections.PastedRoutes) http.HandlerFunc { return p.CatchUp }))
	mux.HandleFunc("POST /integrations/v1/events/replay", s.replay)
	mux.HandleFunc("POST /integrations/v1/first-copy", s.firstCopy)
	mux.HandleFunc("POST /integrations/v1/first-copy/retry", s.retryCopies)
	mux.HandleFunc("POST /erasure/v1/subject", s.erasureRoute)
	mux.HandleFunc("POST /erasure/v1/tenant", s.erasureRoute)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		utilities.WriteCodeMessage(w, http.StatusNotFound, "not_found", "no such integrations route")
	})
	return mux
}

// handout serves the key hand-out route once the feature is ready. The pacing client's budget is
// attached so the answer carries what this replica last learned about the tenant.
func (s *Service) handout(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w) {
		return
	}
	if !modes.ServiceRoleBearer(r, s.serviceKey()) {
		utilities.WriteCodeMessage(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
		return
	}
	s.mu.Lock()
	manager, pacer := s.manager, s.pacer
	s.mu.Unlock()
	if manager == nil {
		utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "integrations_unavailable", "integrations are not available on this server")
		return
	}
	budget := func(integration, tenant string) (connections.BudgetReading, bool) {
		rd, ok := pacer.Budgets().Reading(integration, tenant)
		return connections.BudgetReading{Remaining: rd.Remaining, UpdatedAt: rd.UpdatedAt}, ok
	}
	connections.HandoutHandler(manager, s.serviceKey, connections.WithBudget(budget), connections.WithRenewer(manager.RenewTenant)).ServeHTTP(w, r)
}

// admit writes the 503 and returns false when the feature cannot answer.
func (s *Service) admit(w http.ResponseWriter) bool {
	s.maybeRetry()
	state, reason := s.State()
	if state == Ready {
		return true
	}
	msg := "integrations are not available on this server"
	if reason != "" {
		msg += ": " + reason
	}
	w.Header().Set("Retry-After", "30")
	utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "integrations_unavailable", msg)
	return false
}

func (s *Service) serviceKey() string {
	if s.deps.ServiceRoleKey == nil {
		return ""
	}
	return s.deps.ServiceRoleKey()
}
