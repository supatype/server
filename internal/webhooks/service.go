package webhooks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

// LeaderLock names the advisory lock that makes one replica the webhook sender.
const LeaderLock = "supatype.webhooks.leader"

// DefaultTick is how often the leader looks for due deliveries.
const DefaultTick = time.Second

// startingReason is the reason before the store's first open attempt.
const startingReason = "starting"

// Errors the HTTP and pull surfaces answer with.
var (
	ErrNotFound = errors.New("no such webhook delivery")
	ErrNotReady = errors.New("webhooks: the store is not open yet")
	ErrOff      = errors.New("webhook history is not available on this server")
)

// Deps is everything the service needs from the gateway.
type Deps struct {
	// Manifest returns the manifest being served right now, read on every use so a push is followed.
	Manifest func() *proxy.RouteManifest
	// DSN is the project database. Empty with a pre-opened store attached only happens in tests.
	DSN string
	// Leader elects the sending replica. Nil means a Postgres advisory lock on DSN.
	Leader schedules.Leader
	// Sender makes one signed attempt.
	Sender Sender
	// Secret reads a named environment variable from the server's integration secrets.
	// Nil means config.IntegrationSecret.
	Secret func(name string) (string, bool)
	// DefaultRetentionDays is how long self-host keeps deliveries when no plan limit says otherwise.
	DefaultRetentionDays int
	// Now is the clock. Nil means time.Now; tests move it.
	Now func() time.Time
	// Tick is how often due deliveries are looked for. Zero means DefaultTick.
	Tick time.Duration
	// Jitter adjusts a retry backoff. Nil uses plus or minus 20 percent; tests make it identity.
	Jitter func(time.Duration) time.Duration
}

// Service is the webhook sender and history of one server process.
type Service struct {
	deps Deps
	log  *logrus.Entry

	mu     sync.Mutex
	store  *Store
	reason string

	// Used by the one goroutine running Step.
	lease     schedules.Lease
	lastPrune time.Time
}

// New builds the service. It does nothing until Run.
func New(deps Deps) *Service {
	if deps.Manifest == nil {
		deps.Manifest = func() *proxy.RouteManifest { return nil }
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Tick <= 0 {
		deps.Tick = DefaultTick
	}
	if deps.Secret == nil {
		deps.Secret = config.IntegrationSecret
	}
	if deps.Jitter == nil {
		deps.Jitter = jittered
	}
	return &Service{deps: deps, log: logrus.WithField("component", "webhooks"), reason: startingReason}
}

func (s *Service) now() time.Time { return s.deps.Now() }

func (s *Service) manifest() *proxy.RouteManifest {
	if m := s.deps.Manifest(); m != nil {
		return m
	}
	return &proxy.RouteManifest{Schema: "public"}
}

// Attach gives the service a store the caller opened.
func (s *Service) Attach(st *Store) {
	s.mu.Lock()
	s.store, s.reason = st, ""
	s.mu.Unlock()
}

// Ready reports whether the store is open, so the change-log listener knows it can enqueue.
func (s *Service) Ready() bool {
	st, _ := s.ready()
	return st != nil
}

// Watching is the tables the manifest declares webhooks for. While the service is starting they
// are watched so the slot holds; once it is off for a lasting reason they are not, so WAL drains.
func (s *Service) Watching() proxy.Webhooks {
	if st, why := s.ready(); st == nil && why != startingReason {
		return nil
	}
	return s.manifest().Webhooks
}

func (s *Service) ready() (*Store, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store, s.reason
}

func (s *Service) off(reason string) {
	s.mu.Lock()
	s.reason = reason
	s.mu.Unlock()
}

// Run opens the tables and sends due deliveries until ctx ends.
func (s *Service) Run(ctx context.Context) {
	if !s.open(ctx) {
		return
	}
	tick := time.NewTicker(s.deps.Tick)
	defer tick.Stop()
	for {
		s.Step(ctx)
		select {
		case <-ctx.Done():
			s.stop()
			return
		case <-tick.C:
		}
	}
}

func (s *Service) open(ctx context.Context) bool {
	if s.deps.DSN == "" && s.deps.Leader == nil {
		s.off("no database DSN")
		s.log.Info("webhooks are off: no database DSN")
		<-ctx.Done()
		return false
	}
	if st, _ := s.ready(); st != nil {
		return true
	}
	for ctx.Err() == nil {
		if err := s.prepare(ctx); err == nil {
			return true
		} else {
			s.off("cannot open the tables: " + err.Error())
			s.log.WithError(err).Warn("webhooks are not available yet")
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(10 * time.Second):
		}
	}
	return false
}

func (s *Service) prepare(ctx context.Context) error {
	st, err := OpenStore(ctx, s.deps.DSN)
	if err != nil {
		return err
	}
	if s.deps.Leader == nil {
		leader, err := pgLeader(s.deps.DSN)
		if err != nil {
			st.Close()
			return err
		}
		s.deps.Leader = leader
	}
	s.Attach(st)
	return nil
}

func pgLeader(dsn string) (schedules.Leader, error) {
	cfg, err := pgdial.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	return schedules.NewLeader(db, LeaderLock), nil
}

func (s *Service) stop() {
	if s.lease == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.lease.Release(ctx)
	s.lease = nil
}

func (s *Service) lead(ctx context.Context) bool {
	if s.lease != nil {
		if s.lease.Alive(ctx) {
			return true
		}
		s.lease = nil
	}
	if s.deps.Leader == nil {
		return false
	}
	lease, err := s.deps.Leader.TryAcquire(ctx)
	if err != nil {
		s.log.WithError(err).Warn("could not elect the webhook sender")
		return false
	}
	s.lease = lease
	return lease != nil
}

// Step is one leader pass: prune old finished rows and attempt every delivery that is due.
func (s *Service) Step(ctx context.Context) {
	st, _ := s.ready()
	if st == nil || s.deps.Sender == nil || !s.lead(ctx) {
		return
	}
	now := s.now()
	s.prune(ctx, st, now)
	due, err := st.Due(ctx, now, 20)
	if err != nil {
		s.log.WithError(err).Warn("could not read due webhook deliveries")
		return
	}
	for i := range due {
		if ctx.Err() != nil {
			return
		}
		s.attempt(ctx, st, &due[i])
	}
}

func (s *Service) prune(ctx context.Context, st *Store, now time.Time) {
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < time.Minute {
		return
	}
	s.lastPrune = now
	cutoff := now.Add(-time.Duration(s.retentionDays()) * 24 * time.Hour)
	if err := st.Prune(ctx, cutoff); err != nil {
		s.log.WithError(err).Warn("could not prune webhook deliveries")
	}
}

func (s *Service) retentionDays() int {
	if m := s.deps.Manifest(); m != nil && m.Limits != nil {
		if days := m.Limits.WebhookDeliveryRetention(); days > 0 {
			return days
		}
	}
	if s.deps.DefaultRetentionDays > 0 {
		return s.deps.DefaultRetentionDays
	}
	return 30
}

// OutboundSender adapts the signed sender from internal/outbound to Sender.
type OutboundSender struct{ Webhook *outbound.SignedWebhook }

// Send makes one signed attempt through outbound.SignedWebhook.
func (o OutboundSender) Send(ctx context.Context, del outbound.Delivery, address string, key []byte) outbound.Result {
	return o.Webhook.Send(ctx, del, address, key)
}

func (s *Service) attempt(ctx context.Context, st *Store, row *Delivery) {
	now := s.now()
	attempts, cycle, err := st.Claim(ctx, row.ID, now)
	if err != nil {
		s.log.WithError(err).WithField("delivery", row.ID).Warn("could not claim a webhook delivery")
		return
	}
	started := s.now()
	res, address, key, ok := s.target(row.Webhook)
	if ok {
		res = s.deps.Sender.Send(ctx, outbound.Delivery{
			ID: row.ID, Attempt: attempts, Event: row.Event, Body: row.Payload,
		}, address, key)
	}
	finished := s.now()
	duration := finished.Sub(started).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	attemptStatus := "failed"
	var next *time.Time
	switch res.Outcome {
	case outbound.Delivered:
		attemptStatus = "delivered"
	case outbound.Retry:
		if cycle < MaxAttempts {
			t := finished.Add(s.waitAfter(cycle, res.RetryAfter))
			next = &t
			attemptStatus = "retry"
		}
	}
	if res.Reason == "" && res.Outcome != outbound.Delivered {
		res.Reason = "the target refused the request"
	}
	if err := st.FinishAttempt(ctx, row.ID, attempts, attemptStatus, res, started, finished, duration, next); err != nil {
		s.log.WithError(err).WithField("delivery", row.ID).Warn("could not record a webhook attempt")
	}
	entry := s.log.WithFields(logrus.Fields{"webhook": row.Webhook, "delivery": row.ID, "attempt": attempts, "status": attemptStatus})
	if attemptStatus == "delivered" {
		entry.Info("webhook delivered")
	} else {
		entry.WithField("error", res.Reason).Warn("webhook attempt failed")
	}
}

func (s *Service) target(name string) (outbound.Result, string, []byte, bool) {
	_, decl, found := s.manifest().WebhookNamed(name)
	if !found {
		return outbound.Result{Outcome: outbound.Final, Reason: "the webhook is no longer declared"}, "", nil, false
	}
	address := decl.URL.URL
	if decl.URL.Env != "" {
		value, ok := s.deps.Secret(decl.URL.Env)
		if !ok || strings.TrimSpace(value) == "" {
			return outbound.Result{Outcome: outbound.Final, Reason: fmt.Sprintf("the webhook URL variable %s is not set", decl.URL.Env)}, "", nil, false
		}
		address = strings.TrimSpace(value)
	}
	if strings.TrimSpace(decl.Secret.Env) == "" {
		return outbound.Result{Outcome: outbound.Final, Reason: "the webhook names no signing secret"}, "", nil, false
	}
	secret, ok := s.deps.Secret(decl.Secret.Env)
	if !ok || strings.TrimSpace(secret) == "" {
		return outbound.Result{Outcome: outbound.Final, Reason: fmt.Sprintf("the webhook secret variable %s is not set", decl.Secret.Env)}, "", nil, false
	}
	key, err := outbound.ParseSecret(secret)
	if err != nil {
		return outbound.Result{Outcome: outbound.Final, Reason: err.Error()}, "", nil, false
	}
	return outbound.Result{}, address, key, true
}

func (s *Service) waitAfter(cycle int, retryAfter time.Duration) time.Duration {
	idx := cycle - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(retryWaits) {
		idx = len(retryWaits) - 1
	}
	wait := s.deps.Jitter(retryWaits[idx])
	if retryAfter > outbound.MaxRetryAfter {
		retryAfter = outbound.MaxRetryAfter
	}
	if retryAfter > wait {
		return retryAfter
	}
	return wait
}

func jittered(d time.Duration) time.Duration {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return d
	}
	unit := float64(binary.LittleEndian.Uint64(b[:])>>11) / float64(uint64(1)<<53)
	return time.Duration(float64(d) * (0.8 + 0.4*unit))
}

// Fold is the change-log listener's callback: each watched row change becomes one durable delivery
// per matching webhook. The slot does not advance until the rows are inserted.
func (s *Service) Fold(ctx context.Context, txns []changelog.WebhookTxn) error {
	st, why := s.ready()
	if st == nil {
		if why == startingReason {
			return ErrNotReady
		}
		return nil
	}
	manifest := s.manifest()
	if len(manifest.Webhooks) == 0 {
		return nil
	}
	now := s.now().UTC()
	var seeds []DeliverySeed
	for _, txn := range txns {
		for i, change := range txn.Changes {
			entries := manifest.Webhooks[change.Table]
			if len(entries) == 0 {
				continue
			}
			event, ok := eventFor(change.Op)
			if !ok {
				continue
			}
			names := make([]string, 0, len(entries))
			for name := range entries {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				decl := entries[name]
				if !decl.Fires(change.Op) {
					continue
				}
				id := uuid.Must(uuid.NewV4()).String()
				eventID := fmt.Sprintf("%s:%s.%s:%s:%d:%s", txn.CommitLSN, change.Schema, change.Table, change.Op, txn.First+i, name)
				fields := map[string]any{
					"id": id, "delivery_id": id, "event": event, "model": decl.Model,
					"table": change.Table, "webhook": name, "object": "webhook_delivery",
					"occurred_at": now.Format(time.RFC3339Nano), "commit_lsn": txn.CommitLSN,
				}
				if change.Row != nil {
					fields["record"] = change.Row
				}
				if change.Old != nil {
					fields["old_record"] = change.Old
				}
				if change.Op == "update" {
					fields["changed_fields"] = changedFields(change.Row, change.Old)
				}
				payload, err := encodePayload(fields)
				if err != nil {
					return fmt.Errorf("webhooks: encode payload: %w", err)
				}
				seeds = append(seeds, DeliverySeed{
					ID: id, EventID: eventID, Webhook: name, Model: decl.Model,
					Table: change.Table, Event: event, Payload: payload, OccurredAt: now,
				})
			}
		}
	}
	if err := st.Insert(ctx, seeds); err != nil {
		return fmt.Errorf("webhooks: insert deliveries: %w", err)
	}
	return nil
}

func eventFor(operation string) (string, bool) {
	switch operation {
	case "insert":
		return EventCreate, true
	case "update":
		return EventUpdate, true
	case "delete":
		return EventDelete, true
	default:
		return "", false
	}
}

func changedFields(next, old map[string]json.RawMessage) []string {
	keys := map[string]bool{}
	for k := range next {
		keys[k] = true
	}
	for k := range old {
		keys[k] = true
	}
	var out []string
	for k := range keys {
		if !bytes.Equal(bytes.TrimSpace(next[k]), bytes.TrimSpace(old[k])) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// Listing reports the schema-declared webhooks, sorted by name.
func (s *Service) Listing() Listing {
	var out []WebhookInfo
	for table, entries := range s.manifest().Webhooks {
		for name, decl := range entries {
			info := WebhookInfo{
				Name: name, Model: decl.Model, Table: table, Events: append([]string(nil), decl.Events...),
				URL: decl.URL.URL, URLFromEnv: decl.URL.Env, SecretFromEnv: decl.Secret.Env,
			}
			if info.Events == nil {
				info.Events = []string{}
			}
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if out == nil {
		out = []WebhookInfo{}
	}
	return Listing{Webhooks: out}
}

// Deliveries returns one page of a webhook's stored delivery history, newest first.
func (s *Service) Deliveries(ctx context.Context, name string, limit int, before int64) ([]Delivery, error) {
	st, _ := s.ready()
	if st == nil {
		return nil, ErrOff
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	return st.ListDeliveries(ctx, name, limit, before)
}

// Resend starts a fresh automatic cycle for one delivery and returns it.
func (s *Service) Resend(ctx context.Context, name, id string) (*Delivery, error) {
	st, _ := s.ready()
	if st == nil {
		return nil, ErrOff
	}
	if _, bad := uuid.FromString(id); bad != nil {
		return nil, ErrNotFound
	}
	return st.Resend(ctx, name, id, s.now())
}
