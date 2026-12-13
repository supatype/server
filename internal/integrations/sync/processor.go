package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/erasure"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const (
	// MaxAttempts is how many times an event is tried before it is given up on (state dead).
	MaxAttempts = 8
	// DefaultBatch is how many events one pass claims.
	DefaultBatch = 50
	// DefaultLease is how long a claimed event belongs to its worker before another may take it.
	DefaultLease = 5 * time.Minute
	// PurgeBatch is how many events one delete of the retention pass removes.
	PurgeBatch = 5000

	baseBackoff = time.Second
	maxBackoff  = 10 * time.Minute
	maxReason   = 500
)

// EventStore is the events table as the worker uses it. *store.Store is the real one.
type EventStore interface {
	ClaimEvents(ctx context.Context, limit int, lease time.Duration) ([]store.Event, error)
	CompleteEvent(ctx context.Context, id int64) error
	RetryEvent(ctx context.Context, id int64, next time.Time, reason string) error
	KillEvent(ctx context.Context, id int64, reason string) error
	PurgeEvents(ctx context.Context, doneBefore, deadBefore time.Time, batch int) (int64, error)
	WithLeader(ctx context.Context, fn func(context.Context) error) (bool, error)
}

// DB starts the transaction an event's rows are written in. *pgxpool.Pool is the real one.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Eraser runs an integration's erasure topics. *erasure.Eraser is the real one; it answers
// erasure.ErrInvalid for an event it cannot apply.
type Eraser interface {
	HandleTopic(ctx context.Context, integration string, rule spec.ErasureRule, tenant string, body any) error
}

// Config is what a Processor is built from. Caller, Eraser and Hooks may be nil: an event that needs
// one then fails and is retried.
type Config struct {
	Store  EventStore
	DB     DB
	Set    func() *spec.Set
	Caller Caller
	Eraser Eraser
	Hooks  HookCaller
	// Values supplies the session values of a tenant's connection for fromSession columns. Nil
	// leaves those columns out of every row.
	Values SessionSource
	// Schema is the schema the model tables live in. Empty means public.
	Schema string
	Batch  int
	Lease  time.Duration
	Now    func() time.Time
	Log    *logrus.Entry
}

// Processor drains the events table into rows.
type Processor struct {
	cfg Config
}

// NewProcessor fills the defaults of a Config.
func NewProcessor(cfg Config) *Processor {
	if cfg.Batch <= 0 {
		cfg.Batch = DefaultBatch
	}
	if cfg.Lease <= 0 {
		cfg.Lease = DefaultLease
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = logrus.WithField("component", "integrations.sync")
	}
	return &Processor{cfg: cfg}
}

// RunOnce claims one batch of due events and processes them one after another. It reports how many
// it claimed. Claims use FOR UPDATE SKIP LOCKED, so any number of workers may call it at once.
func (p *Processor) RunOnce(ctx context.Context) (int, error) {
	events, err := p.cfg.Store.ClaimEvents(ctx, p.cfg.Batch, p.cfg.Lease)
	if err != nil {
		return 0, err
	}
	ctx = withSessionCache(ctx)
	for _, ev := range events {
		if ctx.Err() != nil {
			break
		}
		p.finish(ctx, ev, p.process(ctx, ev))
	}
	return len(events), nil
}

// Purge deletes finished events past their retention, on the leader only: done events older than
// done, dead events older than dead. It reports how many went and whether this replica was leader.
func (p *Processor) Purge(ctx context.Context, done, dead time.Duration) (int64, bool, error) {
	var n int64
	led, err := p.cfg.Store.WithLeader(ctx, func(ctx context.Context) error {
		now := p.cfg.Now()
		var perr error
		n, perr = p.cfg.Store.PurgeEvents(ctx, now.Add(-done), now.Add(-dead), PurgeBatch)
		return perr
	})
	return n, led, err
}

// permanentError is a failure a retry cannot cure: the event is given up on at once.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func permanent(err error) error { return &permanentError{err: err} }

var (
	errNotInManifest   = errors.New("the integration is not in the manifest being served")
	errNoRecord        = errors.New("the event has no record at the source's root")
	errNoEraser        = errors.New("no eraser is available")
	errUnsignedErasure = errors.New("refused: erasure and connection removal need a tenant the signature covers, " +
		"and this integration reads its tenant from a header the signature does not cover")
)

// process handles one event. A nil return means it is done, including an event whose topic nothing
// subscribes to.
func (p *Processor) process(ctx context.Context, ev store.Event) error {
	set := p.cfg.Set()
	it, ok := set.Integration(ev.Integration)
	if !ok || it.Events == nil {
		return errNotInManifest
	}
	var body any
	dec := json.NewDecoder(bytes.NewReader(ev.Body))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return permanent(errors.New("the stored event body is not JSON"))
	}
	unsigned := it.Events.Tenant != nil && it.Events.Tenant.Unsigned
	if rule, ok := it.Erasure[ev.Topic]; ok {
		return p.erase(ctx, ev, it, rule, body)
	}
	if fn, ok := it.Events.Handlers[ev.Topic]; ok {
		_, err := p.callHook(ctx, fn, hookPayload{Integration: ev.Integration, Tenant: ev.Tenant, Topic: ev.Topic, EventID: ev.EventID, Object: body})
		return err
	}
	return p.syncTopic(ctx, set, ev, body, unsigned)
}

// erase runs an erasure topic. It never runs on a tenant the signature does not cover: a delete
// leaves nothing to refetch, so nothing could check the tenant, and a stored connection does not
// make it safe. A rule that names tenant.body takes its tenant from the signed body instead, after
// its requires and forbids paths hold (contract decision 38). A refusal is permanent.
func (p *Processor) erase(ctx context.Context, ev store.Event, it spec.Integration, rule spec.ErasureRule, body any) error {
	if err := checkErasureGuards(rule, body); err != nil {
		return permanent(err)
	}
	tenant, err := erasureTenant(it, ev, rule, body)
	if err != nil {
		return permanent(err)
	}
	if p.cfg.Eraser == nil {
		return errNoEraser
	}
	err = p.cfg.Eraser.HandleTopic(ctx, ev.Integration, rule, tenant, body)
	if errors.Is(err, erasure.ErrInvalid) {
		return permanent(err)
	}
	return err
}

// action is one write an event leads to: save rows, remove a record, or leave things as they are.
type action struct {
	table  string
	tenant string
	src    spec.Source
	id     string
	remove bool
	skip   bool
	in     Incoming
	rows   []Row
}

type job struct {
	table  string
	src    spec.Source
	remove bool
}

// jobsFor lists the sources that subscribe to the event's topic, by table name.
func jobsFor(set *spec.Set, ev store.Event) []job {
	sources := set.SourcesFor(ev.Integration)
	tables := make([]string, 0, len(sources))
	for table := range sources {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	var jobs []job
	for _, table := range tables {
		src := sources[table]
		switch {
		case contains(src.Save, ev.Topic):
			jobs = append(jobs, job{table: table, src: src})
		case contains(src.Remove, ev.Topic):
			jobs = append(jobs, job{table: table, src: src, remove: true})
		}
	}
	return jobs
}

// syncTopic plans every write the event leads to (this is where an outside call may happen), then
// makes them all in one transaction.
func (p *Processor) syncTopic(ctx context.Context, set *spec.Set, ev store.Event, body any, unsigned bool) error {
	var acts []action
	for _, j := range jobsFor(set, ev) {
		a, err := p.plan(ctx, ev, body, unsigned, j)
		if err != nil {
			return err
		}
		acts = append(acts, a)
	}
	if len(acts) == 0 {
		return nil
	}
	return p.write(ctx, acts)
}

func (p *Processor) plan(ctx context.Context, ev store.Event, body any, unsigned bool, j job) (action, error) {
	obj, ok := spec.Get(body, j.src.Root)
	if !ok || obj == nil {
		return action{}, permanent(errNoRecord)
	}
	idv, ok := spec.Get(obj, j.src.ID)
	if !ok || idv == nil {
		return action{}, permanent(errNoID)
	}
	a := action{table: j.table, tenant: ev.Tenant, src: j.src, id: rowText(scalar(idv)), remove: j.remove}
	switch {
	case unsigned:
		return p.planUnsigned(ctx, ev, body, a)
	case j.remove:
		return a, nil
	}
	return p.planSave(ctx, ev, body, obj, a)
}

// planUnsigned decides an event whose tenant the signature does not cover. The event supplies only
// the id: the record is refetched and the fetched record is what is saved. A record that is gone
// is removed. A remove event for a record that still exists changes nothing.
func (p *Processor) planUnsigned(ctx context.Context, ev store.Event, body any, a action) (action, error) {
	rf, err := p.refetch(ctx, ev.Integration, ev.Tenant, a.src, a.id)
	switch {
	case err != nil:
		return action{}, err
	case rf.gone:
		a.remove = true
		return a, nil
	case a.remove:
		a.skip = true
		return a, nil
	}
	a.src = shapedSource(a.src)
	return p.planSave(ctx, ev, body, rf.object, a)
}

func (p *Processor) planSave(ctx context.Context, ev store.Event, body, obj any, a action) (action, error) {
	version, err := resolveVersion(a.src, ev, body, obj)
	if err != nil {
		return action{}, err
	}
	session, err := loadSession(ctx, p.cfg.Values, a.src, ev.Tenant)
	if err != nil {
		return action{}, err
	}
	in := Incoming{Tenant: ev.Tenant, Object: obj, Version: version, Session: session}
	base, err := MapRow(a.src, in)
	if err != nil {
		return action{}, permanent(err)
	}
	rows, err := p.transformRows(ctx, ev, a.table, a.src, in, base)
	if err != nil {
		return action{}, err
	}
	a.in, a.rows = in, rows
	return a, nil
}

// resolveVersion reads the record's version where the source says: in the record, in the whole event
// body, or in a header of the delivery. A source with no version has none.
func resolveVersion(src spec.Source, ev store.Event, body, obj any) (any, error) {
	v := src.Version
	if v == nil || src.Columns.Version == "" {
		return nil, nil
	}
	var (
		got any
		ok  bool
	)
	switch {
	case v.Path != "":
		got, ok = spec.Get(obj, v.Path)
	case v.Envelope != "":
		got, ok = spec.Get(body, v.Envelope)
	default:
		got, ok = headerValue(ev.Headers, v.Header)
	}
	if !ok || got == nil {
		return nil, permanent(errNoVersion)
	}
	return got, nil
}

// headerValue reads a stored header by name, whatever the case it was stored in.
func headerValue(headers map[string]string, name string) (any, bool) {
	for k, v := range headers {
		if strings.EqualFold(k, name) && v != "" {
			return v, true
		}
	}
	return nil, false
}

// write makes the planned writes in one transaction as the service role.
func (p *Processor) write(ctx context.Context, acts []action) error {
	tx, err := p.cfg.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE service_role"); err != nil {
		return err
	}
	for _, a := range acts {
		if err := p.apply(ctx, tx, a); err != nil {
			return dbFailure(err)
		}
	}
	return tx.Commit(ctx)
}

func (p *Processor) apply(ctx context.Context, tx pgx.Tx, a action) error {
	target := Target{Schema: p.cfg.Schema, Table: a.table}
	switch {
	case a.skip:
		return nil
	case a.remove:
		_, err := Remove(ctx, tx, target, a.src, a.tenant, a.id)
		return err
	}
	_, err := ApplyRows(ctx, tx, target, a.src, a.in, a.rows)
	return err
}

// dbFailure marks a database error that a retry cannot cure (bad data: class 22 and 23) permanent.
func dbFailure(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (strings.HasPrefix(pg.Code, "22") || strings.HasPrefix(pg.Code, "23")) {
		return permanent(err)
	}
	return err
}

// finish records how an event ended. A failure while the server is shutting down is not recorded:
// the event's lease runs out and it is claimed again.
func (p *Processor) finish(ctx context.Context, ev store.Event, err error) {
	log := p.eventLog(ev)
	var perr error
	switch {
	case err == nil:
		perr = p.cfg.Store.CompleteEvent(ctx, ev.ID)
		log.WithField("status", "done").Info("event processed")
	case ctx.Err() != nil:
		return
	case isPermanent(err):
		perr = p.cfg.Store.KillEvent(ctx, ev.ID, reasonOf(err))
		log.WithField("status", "dead").Warn("event given up on")
	case ev.Attempts >= MaxAttempts:
		perr = p.cfg.Store.KillEvent(ctx, ev.ID, "gave up after "+strconv.Itoa(ev.Attempts)+" attempts: "+reasonOf(err))
		log.WithField("status", "dead").Warn("event given up on")
	default:
		perr = p.cfg.Store.RetryEvent(ctx, ev.ID, p.cfg.Now().Add(delayFor(ev.Attempts, err)), reasonOf(err))
		log.WithField("status", "retry").Warn("event will be retried")
	}
	if perr != nil {
		log.WithField("status", "unrecorded").Error("event outcome could not be stored")
	}
}

func (p *Processor) eventLog(ev store.Event) *logrus.Entry {
	return p.cfg.Log.WithFields(logrus.Fields{
		"integration": ev.Integration, "tenant": ev.Tenant, "topic": ev.Topic, "event_id": ev.EventID,
	})
}

func isPermanent(err error) bool {
	var pe *permanentError
	return errors.As(err, &pe)
}

// delayFor is the wait before the next attempt: one second doubling per attempt up to ten minutes,
// or longer when the outside service asked for more.
func delayFor(attempts int, err error) time.Duration {
	d := baseBackoff
	for i := 1; i < attempts && d < maxBackoff; i++ {
		d *= 2
	}
	d = min(d, maxBackoff)
	var we *waitError
	if errors.As(err, &we) && we.wait > d {
		return we.wait
	}
	return d
}

// reasonOf is the failure text stored with an event and shown to whoever replays it. A database
// error is reduced to its code and message; the detail of one can hold a row's values.
func reasonOf(err error) string {
	var pg *pgconn.PgError
	text := err.Error()
	if errors.As(err, &pg) {
		text = "database error " + pg.Code + ": " + pg.Message
	}
	if len(text) > maxReason {
		text = text[:maxReason]
	}
	return text
}
