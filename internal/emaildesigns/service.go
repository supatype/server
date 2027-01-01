package emaildesigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/serverdb"
)

const (
	defaultTick  = time.Second
	defaultRetry = 10 * time.Second
)

// Why the service is off, as a request is told.
var (
	errNoEmails  = errors.New("this project declares no emails. Add an emails block to the schema and push")
	errNoDSN     = errors.New("this server has no database connection to keep email designs in")
	errNoSchema  = errors.New("the email schema is not in the database yet. The push that adds emails makes it")
	errCannotUse = errors.New("the email tables could not be opened. The server log says why")
)

// Deps is everything the service needs from the gateway.
type Deps struct {
	// Manifest returns the manifest being served right now, read on every use so a push is followed.
	Manifest func() *proxy.RouteManifest
	// DSN is the project database.
	DSN string
	// Check is the renderer's own check of a design before it is published, or nil.
	Check func(name string, design json.RawMessage) error
	// Tick is how often the manifest is read while the store is not open. Zero means one second.
	Tick time.Duration
	// Retry is how long to wait after the store failed to open. Zero means ten seconds.
	Retry time.Duration
}

// Service is the email designs of one server process. With no emails declared it is off and does not
// touch the database. Removing the emails keeps the stored designs.
type Service struct {
	deps Deps
	log  *logrus.Entry

	mu     sync.Mutex
	store  *Store
	reason error
}

// New builds the service. It does nothing until Run.
func New(deps Deps) *Service {
	if deps.Manifest == nil {
		deps.Manifest = func() *proxy.RouteManifest { return nil }
	}
	if deps.Tick <= 0 {
		deps.Tick = defaultTick
	}
	if deps.Retry <= 0 {
		deps.Retry = defaultRetry
	}
	reason := ErrStarting
	if deps.DSN == "" {
		reason = errNoDSN
	}
	return &Service{deps: deps, log: logrus.WithField("component", "emaildesigns"), reason: reason}
}

func (s *Service) manifest() *proxy.RouteManifest {
	if m := s.deps.Manifest(); m != nil {
		return m
	}
	return &proxy.RouteManifest{}
}

func (s *Service) declared(name string) bool {
	_, _, ok := s.manifest().EmailNamed(name)
	return ok
}

// opened is the store once it has opened, whether or not emails are declared now.
func (s *Service) opened() *Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

// ready is the store, or ErrOff wrapped with the reason there is none to use.
func (s *Service) ready() (*Store, error) {
	s.mu.Lock()
	st, reason := s.store, s.reason
	s.mu.Unlock()
	switch {
	case len(s.manifest().Emails) == 0:
		reason = errNoEmails
	case st != nil:
		return st, nil
	}
	return nil, fmt.Errorf("%w: %w", ErrOff, reason)
}

// Pool is the open store's database, for the send queue kept in the same schema. It answers even when
// no email is declared any more, so that the queue can finish what is in it.
func (s *Service) Pool() (*pgxpool.Pool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store == nil {
		return nil, fmt.Errorf("%w: %w", ErrOff, s.reason)
	}
	return s.store.pool, nil
}

// Run waits for emails to be declared, then opens the store, trying again until it can or ctx ends.
// With no database to open it returns at once.
func (s *Service) Run(ctx context.Context) {
	if s.deps.DSN == "" {
		return
	}
	wait := time.Duration(0)
	for s.opened() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = s.deps.Tick
		if len(s.manifest().Emails) > 0 && !s.open(ctx) {
			wait = s.deps.Retry
		}
	}
}

func (s *Service) open(ctx context.Context) bool {
	st, err := OpenStore(ctx, s.deps.DSN, Rules{Declared: s.declared, Check: s.deps.Check})
	switch {
	case serverdb.IsSchemaMissing(err):
		s.off(errNoSchema, nil)
	case err != nil:
		s.off(errCannotUse, err)
	default:
		s.mu.Lock()
		s.store = st
		s.mu.Unlock()
		s.log.Info("email designs are ready")
	}
	return err == nil
}

// off records why there is no store, and logs it once for each new reason.
func (s *Service) off(reason, err error) {
	s.mu.Lock()
	changed := s.reason != reason
	s.reason = reason
	s.mu.Unlock()
	if !changed {
		return
	}
	log := s.log
	if err != nil {
		log = log.WithError(err)
	}
	log.Warn("emails are not available yet: " + reason.Error())
}

// Close releases the store's pool.
func (s *Service) Close() {
	if st := s.opened(); st != nil {
		st.Close()
	}
}

// Live returns the published design of an email, for the sender. It never returns a draft: an email
// with no published design is ErrNotPublished.
func (s *Service) Live(ctx context.Context, name string) (Published, error) {
	st, err := s.ready()
	if err != nil {
		return Published{}, err
	}
	return st.Live(ctx, name)
}

// summary joins what the project declares about name with what is stored for it.
func summary(m *proxy.RouteManifest, name string, state State) Summary {
	out := Summary{Name: name, State: state, Events: []string{}, Details: []string{}}
	table, decl, ok := m.EmailNamed(name)
	if !ok {
		return out
	}
	out.Declared, out.Table, out.Model = true, table, decl.Model
	out.Events = append(out.Events, decl.Events...)
	out.Details = slices.AppendSeq(out.Details, maps.Keys(decl.Details))
	slices.Sort(out.Details)
	return out
}

// List is every email the project declares and every one with a stored design, by name.
func (s *Service) List(ctx context.Context) ([]Summary, error) {
	st, err := s.ready()
	if err != nil {
		return nil, err
	}
	states, err := st.States(ctx, "")
	if err != nil {
		return nil, err
	}
	m := s.manifest()
	names := slices.AppendSeq(m.Emails.Names(), maps.Keys(states))
	slices.Sort(names)
	out := []Summary{}
	for _, name := range slices.Compact(names) {
		out = append(out, summary(m, name, states[name]))
	}
	return out, nil
}

// find is the store and the summary of a name that is declared or stored.
func (s *Service) find(ctx context.Context, name string) (*Store, Summary, error) {
	st, err := s.ready()
	if err != nil {
		return nil, Summary{}, err
	}
	states, err := st.States(ctx, name)
	if err != nil {
		return nil, Summary{}, err
	}
	state, stored := states[name]
	out := summary(s.manifest(), name, state)
	if !stored && !out.Declared {
		return nil, Summary{}, ErrNotFound
	}
	return st, out, nil
}

// Get is one email with its newest version and its published design.
func (s *Service) Get(ctx context.Context, name string) (Detail, error) {
	st, sum, err := s.find(ctx, name)
	if err != nil {
		return Detail{}, err
	}
	out := Detail{Summary: sum}
	if sum.DraftVersion > 0 {
		draft, err := st.Version(ctx, name, sum.DraftVersion)
		if err != nil {
			return Detail{}, err
		}
		out.Draft = &draft
	}
	published, err := st.Live(ctx, name)
	switch {
	case err == nil:
		out.Published = &published
	case !errors.Is(err, ErrNotPublished):
		return Detail{}, err
	}
	return out, nil
}
