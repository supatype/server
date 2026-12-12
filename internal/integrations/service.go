// Package integrations serves what the manifest's integration definitions describe: signed inbound
// events, held connection keys, erasure and the sync of outside rows into model tables.
//
// This file is the shell every part plugs into. Each route answers 501 until the item that builds
// it lands; the shell already decides when the whole feature is unavailable (503), so a part never
// has to.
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

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/serverdb"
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
	// Now is the clock the retry pacing reads. Nil means time.Now; tests move it.
	Now func() time.Time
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
	manager    *connections.Manager
	pacer      *pacing.Client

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
	deps.EventRetention = orDefault(deps.EventRetention, config.DefaultIntegrationsEventRetention)
	deps.FailedEventRetention = orDefault(deps.FailedEventRetention, config.DefaultIntegrationsFailedEventRetention)
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Cipher == nil {
		// Encryption off: cannot fail, there is no key to refuse.
		deps.Cipher, _ = connections.NewCipher("", "", nil)
	}
	s := &Service{deps: deps, log: logrus.WithField("component", "integrations"), ctx: context.Background()}
	s.attempt = s.prepare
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
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.lastAttempt = s.deps.Now()
	s.mu.Unlock()
	if s.attempt(ctx) {
		s.Set()
	}
	<-ctx.Done()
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
	manager := connections.NewManager(st, s.deps.Cipher, s.Set, s.deps.Secrets)
	s.mu.Lock()
	s.store = st
	s.manager = manager
	s.pacer = pacing.NewClient(manager, s.Set, nil)
	s.mu.Unlock()
	s.setState(Ready, "")
	s.log.Info("integrations ready")
	return true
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

// Set is the validated view of the manifest being served, built fresh from it. Problems are logged
// once per distinct manifest content, so a poll that reads the same manifest again stays quiet.
func (s *Service) Set() *spec.Set {
	m := s.deps.Manifest()
	if m == nil {
		return &spec.Set{}
	}
	set, errs := spec.FromManifest(m.Integrations, m.Sources, m.Erasure)
	if len(errs) > 0 && s.firstSighting(m) {
		for _, err := range errs {
			s.log.WithError(err).Error("integration definition left out")
		}
	}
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
	mux.HandleFunc("POST /events/v1/{integration}", s.stub("S2", false))
	mux.HandleFunc("POST /integrations/v1/connections/{integration}/key", s.handout)
	mux.HandleFunc("POST /integrations/v1/events/replay", s.stub("S7", true))
	mux.HandleFunc("POST /erasure/v1/subject", s.stub("S10", true))
	mux.HandleFunc("POST /erasure/v1/tenant", s.stub("S10", true))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such integrations route")
	})
	return mux
}

// stub is the handler of a route whose item is not built: 503 when the feature is off, 401 when the
// route needs the service role and the caller lacks it, and 501 otherwise.
func (s *Service) stub(item string, serviceRole bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.admit(w) {
			return
		}
		if serviceRole && !modes.ServiceRoleBearer(r, s.serviceKey()) {
			writeError(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
			return
		}
		writeError(w, http.StatusNotImplemented, "not_implemented", "this route is not built yet (work item "+item+")")
	}
}

// handout serves the key hand-out route once the feature is ready. The pacing client's budget is
// attached so the answer carries what this replica last learned about the tenant.
func (s *Service) handout(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w) {
		return
	}
	if !modes.ServiceRoleBearer(r, s.serviceKey()) {
		writeError(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
		return
	}
	s.mu.Lock()
	manager, pacer := s.manager, s.pacer
	s.mu.Unlock()
	if manager == nil {
		writeError(w, http.StatusServiceUnavailable, "integrations_unavailable", "integrations are not available on this server")
		return
	}
	budget := func(integration, tenant string) (connections.BudgetReading, bool) {
		rd, ok := pacer.Budgets().Reading(integration, tenant)
		return connections.BudgetReading{Remaining: rd.Remaining, UpdatedAt: rd.UpdatedAt}, ok
	}
	connections.HandoutHandler(manager, s.serviceKey, connections.WithBudget(budget)).ServeHTTP(w, r)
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
	writeError(w, http.StatusServiceUnavailable, "integrations_unavailable", msg)
	return false
}

func (s *Service) serviceKey() string {
	if s.deps.ServiceRoleKey == nil {
		return ""
	}
	return s.deps.ServiceRoleKey()
}

// writeError replies in the error shape every other route of the server uses (see writeJSONError in
// internal/modes): {"code": "...", "message": "..."}.
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}
