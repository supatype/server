// Package changelog feeds after hooks from the Postgres change log.
//
// A listener reads committed changes from its own logical replication slot with wal2json, keeps the
// changes on tables whose after hooks it owns, and calls those hooks through the functions worker.
// So an after hook sees every writer: the API, Studio, functions and plain SQL. One replica reads at
// a time, chosen by a Postgres advisory lock; the rest stand by and take over when it goes. The
// slot moves only after a change is delivered or its retries are spent, so a crash or a scale to
// zero re-reads from where it stopped rather than losing anything. The exception is a slot Postgres
// has invalidated (a failover back to an old primary, or max_slot_wal_keep_size): it can never be
// read again, so the reader replaces it and reports what was lost.
package changelog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/proxy"
)

// Path is where after hooks get their rows.
type Path string

const (
	// PathUnknown: not decided yet, because no after hook exists or the database has not answered.
	// The request path serves until it is decided.
	PathUnknown Path = "unknown"
	// PathChangeLog: the listener delivers after hooks from the change log.
	PathChangeLog Path = "changelog"
	// PathRequest: logical replication is unavailable, so after hooks stay on the request path and
	// miss writes made outside the API.
	PathRequest Path = "request"
)

// Status is what /health reports about after hooks, for `supatype doctor`.
type Status struct {
	Path Path `json:"path"`
	// Reason says why the request path is in use.
	Reason string `json:"reason,omitempty"`
	// Role is "reader" on the replica holding the lock and "standby" elsewhere.
	Role string `json:"role,omitempty"`
	Slot string `json:"slot"`
	// RetainedWALBytes is the WAL the slot holds on disk, as of the reader's last batch.
	RetainedWALBytes int64  `json:"retained_wal_bytes,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	// QueuedSaves and QueuedCalls are the large saves waiting to be sent and the calls they still owe,
	// and OldestQueuedAt is when the one waiting longest was stored.
	QueuedSaves    int64      `json:"queued_saves,omitempty"`
	QueuedCalls    int64      `json:"queued_calls,omitempty"`
	OldestQueuedAt *time.Time `json:"oldest_queued_at,omitempty"`
}

// Config wires a listener to the server.
type Config struct {
	DSN string
	// Schema is the schema the hook map's table names live in.
	Schema func() string
	Hooks  func() map[string]modelhooks.TableHooksView
	Shapes func() modelhooks.ShapeFunc
	// Resolve returns the URL to POST a named function to.
	Resolve    func(function string) (string, error)
	Dispatcher caller
	// Workers caps hook calls in flight. Default 8.
	Workers int
	// Poll is how long to wait when there is nothing to read. Default one second.
	Poll time.Duration
	// Slot overrides SlotName, for tests.
	Slot string
	// FiredOnRequest verifies a request-path mark from the actor marker and names the table whose
	// after hook the request path already fired. Wired to modelhooks.RequestPathMarks.Verify.
	FiredOnRequest func(token string) (string, bool)
	// DeadLetters keeps deliveries whose retries ran out. Nil means they are only logged.
	DeadLetters DeadLetterStore
	// Queue keeps large saves until they are sent, so the changes after them do not wait. Nil means each
	// is sent as it is read.
	Queue QueueStore
	// Rebuild returns the tables whose committed changes feed a content rebuild, keyed by table. Nil
	// or empty means none.
	Rebuild func() map[string]proxy.TableSiteRebuild
	// Fold takes each batch's transactions on those tables before the slot moves past them. Nil means
	// changes on them are not counted.
	Fold FoldFunc
	// RebuildReady says whether the content rebuild count can take a batch right now. Until it can,
	// the tables in Rebuild do not make the listener want a slot. Nil means always.
	RebuildReady func() bool
	// Webhooks returns the tables whose committed changes feed schema-declared outbound webhooks.
	// Nil or empty means none.
	Webhooks func() proxy.Webhooks
	// FoldWebhooks takes each batch's webhook-watched row changes before the slot moves past them, in
	// as many calls as it takes to hand over a bounded number at a time.
	// Nil means changes on those tables are not enqueued.
	FoldWebhooks WebhookFoldFunc
	// WebhooksReady says whether the webhook store can take a batch right now. Nil means always.
	WebhooksReady func() bool
	// Emails returns the tables whose committed changes send schema-declared emails. Nil or empty
	// means none.
	Emails func() proxy.Emails
	// FoldEmails queues the emails of each batch's changes before the slot moves past them. It is
	// shown every column, because the push already checked which ones an email may use.
	FoldEmails WebhookFoldFunc
	// EmailsReady says whether the email queue can take a batch right now. Nil means always.
	EmailsReady func() bool
	// CloseDeadLetters releases whatever DeadLetters holds, such as its connection pool. Optional.
	CloseDeadLetters func()
}

// Listener is the change-log reader. Safe to share; Run it once.
type Listener struct {
	cfg    Config
	sender *sender
	queue  *queue

	dead *DeadLetters

	sessionCheck time.Duration

	mu     sync.RWMutex
	status Status
}

// New builds a listener with defaults filled in.
func New(cfg Config) *Listener {
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.Poll <= 0 {
		cfg.Poll = time.Second
	}
	if cfg.Slot == "" {
		cfg.Slot = SlotName
	}
	l := &Listener{
		cfg:          cfg,
		sessionCheck: sessionCheck,
		sender:       &sender{call: cfg.Dispatcher, resolve: cfg.Resolve, workers: cfg.Workers, attempts: 5, backoff: defaultBackoff},
		status:       Status{Path: PathUnknown, Slot: cfg.Slot},
	}
	if cfg.DeadLetters != nil {
		l.sender.dead = cfg.DeadLetters
		l.dead = NewDeadLetters(cfg.DeadLetters, cfg.Dispatcher, cfg.Resolve, cfg.Hooks)
	}
	if cfg.Queue != nil {
		l.queue = newQueue(cfg.Queue, l.sender, cfg.Hooks)
	}
	return l
}

// Close releases the dead-letter store's resources. Call it once, after Run has returned for good
// (its context ended), since replays and discards use the store until then. Safe on a nil listener.
func (l *Listener) Close() {
	if l != nil && l.cfg.CloseDeadLetters != nil {
		l.cfg.CloseDeadLetters()
	}
}

// DeadLetters is the service for listing, replaying and discarding dead letters, or nil when the
// listener has no store (and on a nil listener).
func (l *Listener) DeadLetters() *DeadLetters {
	if l == nil {
		return nil
	}
	return l.dead
}

// Status is a snapshot for health reporting.
func (l *Listener) Status() Status {
	if l == nil {
		return Status{Path: PathUnknown}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.status
}

// Active reports whether after hooks come from the change log. True on every replica once the
// database is known to support it, reader or standby alike, because then no replica may also fire
// them from the request path.
func (l *Listener) Active() bool {
	return l.Status().Path == PathChangeLog
}

// Run reads until ctx ends, reconnecting after failures, and returns early only when the database
// cannot support the listener at all.
func (l *Listener) Run(ctx context.Context) {
	for attempt := 0; ctx.Err() == nil; attempt++ {
		err := l.session(ctx)
		var unsupported *UnsupportedError
		if errors.As(err, &unsupported) {
			l.update(func(s *Status) { s.Path, s.Reason, s.Role = PathRequest, unsupported.Reason, "" })
			return
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			l.update(func(s *Status) {
				s.LastError, s.Role = err.Error(), ""
				s.QueuedSaves, s.QueuedCalls, s.OldestQueuedAt = 0, 0, nil
			})
			Log().WithError(err).Warn("change-log session ended; reconnecting")
		}
		sleep(ctx, defaultBackoff(min(attempt, 4)))
	}
}

// Log is the logger every part of the after-hook listener writes through, its bootstrap included.
func Log() *logrus.Entry {
	return logrus.WithField("component", "after_hook_listener")
}

// update changes the status and logs once whenever the path changes.
func (l *Listener) update(fn func(*Status)) {
	l.mu.Lock()
	before := l.status.Path
	fn(&l.status)
	after := l.status
	l.mu.Unlock()
	if after.Path == before {
		return
	}
	log := Log().WithFields(logrus.Fields{"path": after.Path, "slot": after.Slot})
	switch after.Path {
	case PathChangeLog:
		log.Info("after hooks are delivered from the change log, so they see every writer")
	case PathRequest:
		log.WithField("reason", after.Reason).Warn("after hooks fall back to the request path and miss writes made outside the API; run `supatype db check`")
	}
}

// session is one connection's life: wait for work, make sure the slot exists, take the reader lock,
// replace the slot if it is dead, read.
func (l *Listener) session(ctx context.Context) error {
	conn, err := pgdial.Connect(ctx, l.cfg.DSN)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	// One read decodes a whole transaction before its first row comes back, and a role's own limit is
	// sized for API queries. A large import would be cut off at the same place every time.
	if _, err := conn.Exec(ctx, `SET statement_timeout = 0`); err != nil {
		return err
	}
	s := slot{conn: conn, name: l.cfg.Slot}

	if err := l.waitForWork(ctx, s); err != nil {
		return err
	}
	if err := s.ensure(ctx); err != nil {
		return err
	}
	l.update(func(st *Status) { st.Path, st.Reason, st.Role, st.LastError = PathChangeLog, "", "standby", "" })
	if err := l.waitForLock(ctx, s); err != nil {
		return err
	}
	notice, err := l.replaceInvalidated(ctx, s)
	if err != nil {
		return err
	}
	l.update(func(st *Status) { st.Role, st.LastError = "reader", notice })
	return l.read(ctx, s)
}

// replaceInvalidated drops and recreates a slot Postgres has invalidated, returning what to report,
// or "" when the slot is fine. Only the holder of the reader lock may call it, so replicas cannot
// race. A slot that dies during a read fails that read, and the next session comes through here
// after Run's backoff, as does a failure in here.
func (l *Listener) replaceInvalidated(ctx context.Context, s slot) (string, error) {
	lost, err := s.invalidated(ctx)
	if err != nil || lost == nil {
		return "", err
	}
	if err := s.drop(ctx); err != nil {
		return "", err
	}
	// Logged before the create, so the loss is on record even if the create fails.
	Log().WithFields(logrus.Fields{"slot": s.name, "reason": lost.reason, "lost_after_lsn": lost.position}).
		Error("Postgres invalidated the replication slot, so it was dropped and is being recreated; changes after this position are lost to after hooks, webhooks, emails and content rebuilds")
	notice := fmt.Sprintf("replication slot invalidated (%s): changes after %s were lost", lost.reason, lost.position)
	return notice, s.create(ctx)
}

// waitForWork holds off creating a slot until some table has an after hook the listener owns,
// because an unread slot only piles up WAL. A slot that already exists is drained regardless, so
// removing the last hook does not leave WAL stranded behind it.
func (l *Listener) waitForWork(ctx context.Context, s slot) error {
	for {
		if l.wanted() {
			return nil
		}
		exists, err := s.exists(ctx)
		if err != nil || exists {
			return err
		}
		if !sleep(ctx, 5*l.cfg.Poll) {
			return ctx.Err()
		}
	}
}

func (l *Listener) wanted() bool {
	b := l.builder()
	if len(l.rebuildMap()) > 0 && l.cfg.Fold != nil && (l.cfg.RebuildReady == nil || l.cfg.RebuildReady()) {
		return true
	}
	if len(l.webhooksMap()) > 0 && l.cfg.FoldWebhooks != nil && (l.cfg.WebhooksReady == nil || l.cfg.WebhooksReady()) {
		return true
	}
	if len(l.emailsMap()) > 0 && l.cfg.FoldEmails != nil && (l.cfg.EmailsReady == nil || l.cfg.EmailsReady()) {
		return true
	}
	for table := range b.hooks {
		if b.handles(b.schema, table) {
			return true
		}
	}
	return false
}

// waitForLock stands by until this replica holds the reader lock.
func (l *Listener) waitForLock(ctx context.Context, s slot) error {
	for {
		held, err := s.tryLock(ctx)
		if err != nil || held {
			return err
		}
		if !sleep(ctx, 5*l.cfg.Poll) {
			return ctx.Err()
		}
	}
}

// read is the reader loop: one batch at a time, pausing while a schema push runs.
func (l *Listener) read(ctx context.Context, s slot) error {
	// The queue is closed before the session is, since the reader lock that lets it send goes with it.
	defer l.queue.start(ctx)()
	for {
		// Asked here as well as when a save is stored, so what an earlier session left is sent even if
		// nothing more is ever written.
		if !l.queue.ready(ctx) && l.queue.holding() {
			if !sleep(ctx, l.cfg.Poll) {
				return ctx.Err()
			}
			continue
		}
		pushing, err := s.pushLockHeld(ctx)
		if err != nil {
			return err
		}
		n := 0
		if !pushing {
			if n, err = l.readBatch(ctx, s); err != nil {
				return err
			}
		}
		if wal, err := s.retainedWAL(ctx); err == nil {
			l.update(func(st *Status) { st.RetainedWALBytes = wal })
		}
		l.reportQueue(ctx)
		if pause := l.pause(n); pause > 0 && !sleep(ctx, pause) {
			return ctx.Err()
		}
	}
}

// nothingOwed is the pause after a batch that owed no hook anything, while the queue is sending. The
// queue writes to the database for every call it makes, and each write would bring another read at once.
const nothingOwed = 250 * time.Millisecond

// pause is how long to wait after a read, given what it returned.
func (l *Listener) pause(n int) time.Duration {
	switch n {
	case 0:
		return l.cfg.Poll
	case 1:
		if l.queue.sending() {
			return min(nothingOwed, l.cfg.Poll)
		}
	}
	return 0
}

// reportQueue puts what the queue owes on the status.
func (l *Listener) reportQueue(ctx context.Context) {
	owed := l.queue.count(ctx)
	l.update(func(st *Status) {
		st.QueuedSaves, st.QueuedCalls, st.OldestQueuedAt = owed.Saves, owed.Calls, nil
		if !owed.Oldest.IsZero() {
			st.OldestQueuedAt = &owed.Oldest
		}
	})
}

// readBatch folds one batch into the content rebuild count, delivers or queues it, and then moves the
// slot past it, returning how many hooked saves it held, and one for the batch. The slot does not move
// if delivery or the fold was cut short.
func (l *Listener) readBatch(ctx context.Context, s slot) (int, error) {
	b := l.builder()
	rebuild := l.rebuildMap()
	webhooks, emails := l.webhooksMap(), l.emailsMap()
	read, err := peekBatch(ctx, s, func(schema, table string) bool {
		return b.handles(schema, table) || watchedRebuild(rebuild, schema, b.schema, table) ||
			watchedTable(webhooks, schema, b.schema, table) || watchedTable(emails, schema, b.schema, table)
	})
	if err != nil {
		return 0, err
	}
	defer read.close()
	if read.last == "" {
		return 0, nil
	}
	// Counted before any hook goes out, so a fold that cannot take the batch holds the slot without
	// re-sending hooks on every read. A batch read again is counted once, by its commit LSN.
	if err := l.fold(ctx, read.txns, rebuild, b.schema); err != nil {
		return 0, err
	}
	if err := l.foldWebhooks(ctx, read, webhooks, b.schema); err != nil {
		return 0, err
	}
	if err := l.foldEmails(ctx, read, emails, b.schema); err != nil {
		return 0, err
	}
	calls := newSpool()
	defer calls.close()
	// Rendered after the read, since the session cannot run a query while the slot is streaming.
	owed, err := b.series(ctx, read, pgRenderer{conn: s.conn}, calls)
	if err != nil {
		return 0, err
	}
	// The calls hold their own rows, so a delivery that takes minutes need not keep the changes too.
	read.changes.close()
	if err := l.deliver(ctx, s, owed); err != nil {
		return 0, err
	}
	if err := s.advance(ctx, read.last); err != nil {
		return 0, err
	}
	l.queue.passed(ctx, read.last)
	return len(owed) + 1, nil
}

// sessionCheck is how often a delivery checks that the session holding the reader lock is alive.
const sessionCheck = 15 * time.Second

// deliver queues the large saves of a batch and sends every call of the others. Those can take many
// minutes too, so the session is checked meanwhile. If it is lost the delivery stops, because the reader lock went with it and
// another replica may now be sending the same calls.
func (l *Listener) deliver(ctx context.Context, s slot, owed []*series) error {
	if len(owed) == 0 {
		return ctx.Err()
	}
	// Rendering a large save can take a while too, so the lock is checked before the first call.
	if _, err := s.retainedWAL(ctx); err != nil {
		return fmt.Errorf("the change-log session was lost before a delivery: %w", err)
	}
	sending, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	done := make(chan struct{})
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		if err := l.checkSession(ctx, s, done); err != nil {
			stop(fmt.Errorf("the change-log session was lost during a delivery: %w", err))
		}
	}()
	direct, err := l.queue.route(sending, owed)
	if err == nil {
		err = l.sender.sendAll(sending, direct)
	}
	close(done)
	// The session takes one query at a time, so wait for a check in progress.
	<-checked
	if cause := context.Cause(sending); cause != nil {
		return cause
	}
	return err
}

// checkSession uses the session every so often until done, which also keeps it from idling out. It
// returns the error of the first check that fails.
func (l *Listener) checkSession(ctx context.Context, s slot, done <-chan struct{}) error {
	t := time.NewTicker(l.sessionCheck)
	defer t.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-t.C:
		}
		wal, err := s.retainedWAL(ctx)
		if err != nil {
			return err
		}
		l.update(func(st *Status) { st.RetainedWALBytes = wal })
	}
}

// peekBatch reads the batch without moving the slot. The caller closes what it returns.
func peekBatch(ctx context.Context, s slot, wants func(schema, table string) bool) (*batch, error) {
	read := &batch{changes: newSpool()}
	asm := newAssembler(wants, read.changes)
	var err error
	read.last, err = s.peek(ctx, func(data []byte) error {
		txn, err := asm.feed(data)
		if txn != nil && len(txn.Sections) > 0 {
			read.txns = append(read.txns, txn)
		}
		return err
	})
	if err == nil {
		err = read.changes.seal()
	}
	if err != nil {
		read.close()
		return nil, err
	}
	return read, nil
}

// fold hands the batch's watched transactions to the content rebuild count.
func (l *Listener) fold(ctx context.Context, txns []*Txn, rebuild map[string]proxy.TableSiteRebuild, schema string) error {
	if l.cfg.Fold == nil || len(rebuild) == 0 {
		return nil
	}
	batch := folds(txns, rebuild, schema)
	if len(batch) == 0 {
		return nil
	}
	return l.cfg.Fold(ctx, batch)
}

// foldWebhooks hands the batch's webhook-watched row changes to the webhook service before the slot
// moves past them.
func (l *Listener) foldWebhooks(ctx context.Context, read *batch, webhooks proxy.Webhooks, schema string) error {
	if l.cfg.FoldWebhooks == nil || len(webhooks) == 0 {
		return nil
	}
	var shapes modelhooks.ShapeFunc
	if l.cfg.Shapes != nil {
		shapes = l.cfg.Shapes()
	}
	return read.eachWebhookChunk(webhooks, schema, shapes, func(txns []WebhookTxn) error {
		return l.cfg.FoldWebhooks(ctx, txns)
	})
}

// foldEmails hands the batch's changes on tables that send emails to the email queue.
func (l *Listener) foldEmails(ctx context.Context, read *batch, emails proxy.Emails, schema string) error {
	if l.cfg.FoldEmails == nil || len(emails) == 0 {
		return nil
	}
	watched := func(from, table string) bool { return watchedTable(emails, from, schema, table) }
	return read.eachRowChunk(watched, nil, func(txns []WebhookTxn) error { return l.cfg.FoldEmails(ctx, txns) })
}

// builder snapshots the hook map and shapes for one batch, so a manifest reload mid-batch cannot
// judge half a transaction by one map and half by another.
func (l *Listener) builder() builder {
	schema := "public"
	if l.cfg.Schema != nil && l.cfg.Schema() != "" {
		schema = l.cfg.Schema()
	}
	shapes := modelhooks.ShapeFunc(func(string) (modelhooks.TableShape, bool) { return modelhooks.TableShape{}, false })
	if l.cfg.Shapes != nil {
		shapes = l.cfg.Shapes()
	}
	var hooks map[string]modelhooks.TableHooksView
	if l.cfg.Hooks != nil {
		hooks = l.cfg.Hooks()
	}
	return builder{schema: schema, hooks: hooks, shapes: shapes, newID: newRequestID, firedOnRequest: l.cfg.FiredOnRequest}
}

// renderFailed logs a group delivered with decoded rather than rendered values.
func renderFailed(table string, err error) {
	Log().WithField("table", table).WithError(err).Warn("could not render rows as PostgREST would; delivering them as decoded")
}

func newRequestID() string {
	return uuid.Must(uuid.NewV4()).String()
}

// rebuildMap is the tables that feed a content rebuild, as the manifest holds them now.
func (l *Listener) rebuildMap() map[string]proxy.TableSiteRebuild {
	if l.cfg.Rebuild == nil {
		return nil
	}
	return l.cfg.Rebuild()
}

// webhooksMap is the tables with schema-declared webhooks, as the manifest holds them now.
func (l *Listener) webhooksMap() proxy.Webhooks {
	if l.cfg.Webhooks == nil {
		return nil
	}
	return l.cfg.Webhooks()
}

// emailsMap is the tables that send emails, as the manifest holds them now.
func (l *Listener) emailsMap() proxy.Emails {
	if l.cfg.Emails == nil {
		return nil
	}
	return l.cfg.Emails()
}

// folds reduces a batch to the transactions a content rebuild counts, against one snapshot of the map.
func folds(txns []*Txn, rebuild map[string]proxy.TableSiteRebuild, schema string) []FoldTxn {
	var out []FoldTxn
	for _, txn := range txns {
		if f, ok := foldTxn(txn, rebuild, schema); ok {
			out = append(out, f)
		}
	}
	return out
}
