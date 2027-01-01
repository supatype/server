package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	gosync "sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const (
	// DefaultCopyLimit is how many tenants are copied side by side.
	DefaultCopyLimit = 4
	// DefaultCopyLease is how long a copy may go without saving a page before another worker takes it
	// over. A copy saves its progress after every page, so a live one never reaches it.
	DefaultCopyLease = 10 * time.Minute

	maxCopyAttempts = 8
	// reauthDelay is how long a stopped copy waits when nothing pulls it forward. The next sign-in
	// does (OnNewTenant), so this is only the longest it waits without one.
	reauthDelay = time.Hour
	// inlineWaitCap is the longest a copy sleeps on a 429 before handing the row back, and
	// maxInlineWaits how many times in a row it does so for one page.
	inlineWaitCap  = 30 * time.Second
	maxInlineWaits = 5
)

// SyncStore is the sync_state table as the runner uses it. *store.Store is the real one.
type SyncStore interface {
	EnsureSyncState(ctx context.Context, integration, tenant string, tables []string) error
	EnsureMissingSyncState(ctx context.Context, integration string, tables []string) error
	ClaimSync(ctx context.Context, limit int, lease time.Duration) ([]store.SyncRow, error)
	SaveSyncProgress(ctx context.Context, k store.SyncKey, cursor string) error
	FinishSync(ctx context.Context, k store.SyncKey) error
	DeferSync(ctx context.Context, k store.SyncKey, next time.Time, attempts int, reason string) error
	FailSync(ctx context.Context, k store.SyncKey, reason string) error
	WithLeader(ctx context.Context, fn func(context.Context) error) (bool, error)
}

// RunnerConfig is what a Runner is built from.
type RunnerConfig struct {
	Store  SyncStore
	DB     DB
	Set    func() *spec.Set
	Caller Caller
	// Values supplies the session values of a tenant's connection for fromSession columns. Nil
	// leaves those columns out of every row.
	Values SessionSource
	// Schema is the schema the model tables live in. Empty means public.
	Schema string
	// Phases is the store of the nightly changes and the weekly sweep. Nil turns both off.
	Phases PhaseStore
	// CatchUps is the store of the catch-ups a hook does, and Hooks what calls that hook. Nil turns
	// them off.
	CatchUps CatchUpStore
	Hooks    HookCaller
	// Limit is how many tenants are copied at once; Lease is see DefaultCopyLease.
	Limit int
	Lease time.Duration
	// ChangesEvery and SweepEvery are how long a tenant's model waits between runs of each.
	ChangesEvery time.Duration
	SweepEvery   time.Duration
	Now          func() time.Time
	// Sleep waits d or until ctx ends. Nil sleeps for real; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	Log   *logrus.Entry
}

// Runner copies every row of an outside service into the model tables the first time a tenant
// connects. It keeps its place in integrations.sync_state, so a restart picks up at the last saved
// page.
type Runner struct {
	cfg RunnerConfig
	// warned holds the "not available" notes already logged, so each is logged once.
	warned gosync.Map
}

// NewRunner fills the defaults of a RunnerConfig.
func NewRunner(cfg RunnerConfig) *Runner {
	if cfg.Limit <= 0 {
		cfg.Limit = DefaultCopyLimit
	}
	if cfg.Lease <= 0 {
		cfg.Lease = DefaultCopyLease
	}
	if cfg.ChangesEvery <= 0 {
		cfg.ChangesEvery = DefaultChangesEvery
	}
	if cfg.SweepEvery <= 0 {
		cfg.SweepEvery = DefaultSweepEvery
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepFor
	}
	if cfg.Log == nil {
		cfg.Log = logrus.WithField("component", "integrations.firstcopy")
	}
	return &Runner{cfg: cfg}
}

func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// OnNewTenant makes the first copy of each of the integration's synced models due now for a tenant
// that just got a connection. A tenant whose copy was stopped by a refused key is pulled forward, so
// signing in again resumes it. It never fails the caller: a failure is logged and the next
// connection tries again.
func (r *Runner) OnNewTenant(ctx context.Context, integration, tenant string) {
	if _, err := r.ScheduleFirstCopy(ctx, integration, tenant); err != nil {
		r.cfg.Log.WithFields(logrus.Fields{"integration": integration, "tenant": tenant, "status": "unrecorded"}).
			Error("the first copy could not be scheduled")
	}
	r.startCatchUp(ctx, integration, tenant)
}

// ScheduleFirstCopy is what OnNewTenant does, with the failure returned: it makes the first copy of
// each copyable model due now and says how many models that was. The admin route that starts a
// static-key integration's first copy calls it.
func (r *Runner) ScheduleFirstCopy(ctx context.Context, integration, tenant string) (int, error) {
	tables := r.copyTables(integration)
	if len(tables) == 0 {
		return 0, nil
	}
	if err := r.cfg.Store.EnsureSyncState(ctx, integration, tenant, tables); err != nil {
		return 0, err
	}
	return len(tables), nil
}

// copyTables lists, in name order, the tables of an integration whose first copy this server can run.
// A page style that is not built is logged and left out.
func (r *Runner) copyTables(integration string) []string {
	var tables []string
	for table, src := range r.cfg.Set().SourcesFor(integration) {
		switch {
		case src.FirstCopy == nil:
		case !listingPageBuilt(store.PhaseFirstCopy, src.FirstCopy.Page.Style):
			r.cfg.Log.Infof("integration %s: %s is not available in this server", integration, src.FirstCopy.Page.Style)
		default:
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	return tables
}

// Tick runs the due copies, nightly changes and weekly sweeps when this replica holds the leader lock,
// and reports whether it did. Each round takes one sync per tenant and runs those side by side; rounds
// go on until nothing is due, so a tenant with several models is synced one model after another and
// never two at once.
func (r *Runner) Tick(ctx context.Context) (bool, error) {
	return r.cfg.Store.WithLeader(ctx, func(ctx context.Context) error {
		r.reconcileSources(ctx)
		r.ensureCatchUps(ctx)
		r.schedule(ctx)
		return r.drain(ctx)
	})
}

// reconcileSources gives every stored connection the first copy of any copyable model it has no sync
// state for yet, so a model a push adds to an integration already connected is copied without waiting
// for a new sign-in. It never fails the tick: a failure is logged and the next pass tries again.
func (r *Runner) reconcileSources(ctx context.Context) {
	seen := make(map[string]bool)
	for _, src := range r.cfg.Set().Sources {
		if seen[src.Integration] {
			continue
		}
		seen[src.Integration] = true
		tables := r.copyTables(src.Integration)
		if len(tables) == 0 {
			continue
		}
		if err := r.cfg.Store.EnsureMissingSyncState(ctx, src.Integration, tables); err != nil && ctx.Err() == nil {
			r.cfg.Log.WithFields(logrus.Fields{"integration": src.Integration, "status": "unrecorded"}).
				Error("new sources could not be scheduled")
		}
	}
}

// claim takes the due first copies, and with the room left the due periodic runs.
func (r *Runner) claim(ctx context.Context) ([]store.SyncRow, error) {
	rows, err := r.cfg.Store.ClaimSync(ctx, r.cfg.Limit, r.cfg.Lease)
	if err != nil || r.cfg.Phases == nil || len(rows) >= r.cfg.Limit {
		return rows, err
	}
	more, err := r.cfg.Phases.ClaimPhases(ctx, store.PeriodicPhases, r.cfg.Limit-len(rows), r.cfg.Lease)
	if err != nil && len(rows) > 0 {
		// The copies already claimed still run; the periodic claim is tried again on the next pass.
		r.cfg.Log.WithError(err).Error("the nightly and weekly syncs could not be claimed")
		return rows, nil
	}
	return append(rows, more...), err
}

func (r *Runner) drain(ctx context.Context) error {
	for ctx.Err() == nil {
		rows, err := r.claim(ctx)
		if err != nil || len(rows) == 0 {
			return err
		}
		var wg gosync.WaitGroup
		for _, row := range rows {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.run(ctx, row)
			}()
		}
		wg.Wait()
	}
	return nil
}

// run copies one claimed row and records how it ended. A copy cut short by the server shutting down
// is not recorded: the row stays running, and its lease runs out.
func (r *Runner) run(ctx context.Context, row store.SyncRow) {
	res, err := r.work(ctx, row)
	if ctx.Err() != nil {
		return
	}
	r.settle(ctx, row, res, err)
}

// passResult is what a pass did: how many pages it read, how many rows it saved or deleted, and the
// high-water mark a changes pass reached.
type passResult struct {
	pages int
	rows  int
	mark  string
}

// work runs the pass the row's phase names. A row with no phase is a first copy.
func (r *Runner) work(ctx context.Context, row store.SyncRow) (passResult, error) {
	switch row.Phase {
	case store.PhaseChanges:
		return r.changesRow(ctx, row)
	case store.PhaseSweep:
		return r.sweepRow(ctx, row)
	case store.PhaseCatchUp:
		return r.catchUpRow(ctx, row)
	}
	pages, err := r.copyRow(ctx, row)
	return passResult{pages: pages}, err
}

// resumable says whether a pass of the phase picks up at the page it stopped at. The first copy and a
// catch-up do: a changes pass saves its mark at the end and a sweep starts over, so for those a page read
// before a failure is not progress.
func resumable(phase string) bool {
	return phase != store.PhaseChanges && phase != store.PhaseSweep
}

func (r *Runner) rowLog(row store.SyncRow, res passResult, status string) *logrus.Entry {
	return r.cfg.Log.WithFields(logrus.Fields{
		"integration": row.Integration, "tenant": row.Tenant, "model": row.Table,
		"phase": row.Phase, "pages": res.pages, "rows": res.rows, "status": status,
	})
}

// settle stores the outcome of a copy. A refused key stops the tenant's copy and leaves it due for
// after the next sign-in. A failure that cannot clear, or one that kept coming back, marks the row
// failed with the reason; a failure that may clear is retried after a backoff. A page saved since the
// last failure restarts the count.
func (r *Runner) settle(ctx context.Context, row store.SyncRow, res passResult, err error) {
	attempts := row.Attempts
	if res.pages > 0 && resumable(row.Phase) {
		attempts = 0
	}
	status, serr := r.outcome(ctx, row, res, attempts, err)
	if serr != nil {
		r.rowLog(row, res, "unrecorded").Error("the sync's outcome could not be stored")
		return
	}
	r.rowLog(row, res, status).Info("sync pass ended")
}

// finishPass records a pass that read everything it was meant to. A first copy is done for good; a
// changes or sweep pass waits for its next turn, a changes pass keeping the mark it reached.
func (r *Runner) finishPass(ctx context.Context, row store.SyncRow, res passResult) error {
	switch row.Phase {
	case store.PhaseChanges:
		return r.cfg.Phases.CompletePhase(ctx, row.SyncKey, r.cfg.Now().Add(r.cfg.ChangesEvery), res.mark)
	case store.PhaseSweep:
		return r.cfg.Phases.CompletePhase(ctx, row.SyncKey, r.cfg.Now().Add(r.cfg.SweepEvery), "")
	case store.PhaseCatchUp:
		return r.cfg.Phases.CompletePhase(ctx, row.SyncKey, r.cfg.Now().Add(r.catchUpEvery(row.Integration)), res.mark)
	}
	return r.cfg.Store.FinishSync(ctx, row.SyncKey)
}

// outcome writes what a pass led to and names it for the log.
func (r *Runner) outcome(ctx context.Context, row store.SyncRow, res passResult, attempts int, err error) (string, error) {
	var we *waitError
	switch {
	case err == nil:
		return "done", r.finishPass(ctx, row, res)
	case errors.Is(err, store.ErrNotRunning):
		return "replaced", nil
	case errors.Is(err, errStopped):
		return "stopped", r.deferTo(ctx, row, r.cfg.Now().Add(reauthDelay), attempts, err)
	case isPermanent(err):
		return "failed", r.giveUp(ctx, row, reasonOf(err))
	case errors.As(err, &we):
		return "waiting", r.deferTo(ctx, row, r.cfg.Now().Add(delayFor(attempts, err)), attempts, err)
	case attempts+1 >= maxCopyAttempts:
		reason := "gave up after " + strconv.Itoa(attempts+1) + " attempts: " + reasonOf(err)
		return "failed", r.giveUp(ctx, row, reason)
	}
	return "retry", r.deferTo(ctx, row, r.cfg.Now().Add(delayFor(attempts+1, err)), attempts+1, err)
}

func (r *Runner) deferTo(ctx context.Context, row store.SyncRow, next time.Time, attempts int, err error) error {
	return r.cfg.Store.DeferSync(ctx, row.SyncKey, next, attempts, reasonOf(err))
}

// copyRow pages through the outside service from the saved cursor, saving each page and then its
// cursor. It returns how many pages it saved.
func (r *Runner) copyRow(ctx context.Context, row store.SyncRow) (int, error) {
	src, lst, err := r.listing(row)
	if err != nil {
		return 0, err
	}
	return r.walk(ctx, row, lst, row.Cursor, pageSink{
		take: func(ctx context.Context, page graphPage) error { return r.savePage(ctx, row, src, page.items) },
		advance: func(ctx context.Context, cursor string) error {
			return r.cfg.Store.SaveSyncProgress(ctx, row.SyncKey, cursor)
		},
	})
}

// pageSink is what a pass does with the pages it reads: take handles one page, and advance runs after
// a page that another follows, with the cursor of that next page.
type pageSink struct {
	take    func(ctx context.Context, page graphPage) error
	advance func(ctx context.Context, cursor string) error
}

// walk reads pages from cursor to the last, handing each to the sink. It returns how many pages it
// read and took. Every pass that lists the outside service reads through here, so the pacing, the
// 429 waits and the sorting of failures are the same for all of them.
func (r *Runner) walk(ctx context.Context, row store.SyncRow, lst *spec.Listing, cursor string, sink pageSink) (int, error) {
	pages := 0
	for {
		page, err := r.fetch(ctx, row, lst, cursor)
		if err != nil {
			return pages, err
		}
		if err := sink.take(ctx, page); err != nil {
			return pages, err
		}
		pages++
		if lst.Page.Style == spec.PageSingle || !page.more {
			return pages, nil
		}
		if page.end == "" || page.end == cursor {
			return pages, permanent(errCursorStuck)
		}
		cursor = page.end
		if err := sink.advance(ctx, cursor); err != nil {
			return pages, err
		}
	}
}

// listing finds the model's list for the row's phase in the manifest being served and returns the
// source as the list reads it. A model that lost its list, or one whose page style is not built, or
// one whose version cannot be read from a list record (so an older record could replace a newer
// row), is a failure no retry cures.
func (r *Runner) listing(row store.SyncRow) (spec.Source, *spec.Listing, error) {
	src, ok := r.cfg.Set().SourcesFor(row.Integration)[row.Table]
	if !ok {
		return spec.Source{}, nil, permanent(errNoFirstCopy)
	}
	lst, err := phaseListing(row.Phase, src)
	if err != nil {
		return spec.Source{}, nil, permanent(err)
	}
	if !listingPageBuilt(row.Phase, lst.Page.Style) {
		return spec.Source{}, nil, permanent(errPageStyle)
	}
	shaped := shapedBy(src, lst.Shape)
	if shaped.Columns.Version != "" && (shaped.Version == nil || shaped.Version.Path == "") {
		return spec.Source{}, nil, permanent(errNoListVersion)
	}
	return shaped, lst, nil
}

// listingPageBuilt says whether this server runs a listing page style for a phase. A single-object
// listing is built for a first copy and a sweep, never for changes.
func listingPageBuilt(phase, style string) bool {
	if style == spec.PageGraphQLCursor {
		return true
	}
	return style == spec.PageSingle && phase != store.PhaseChanges
}

// phaseListing is the list a phase reads. A sweep reads the first copy's list, for its ids only; the
// changes pass reads the changes block, when its style is built.
func phaseListing(phase string, src spec.Source) (*spec.Listing, error) {
	if phase == store.PhaseChanges {
		if src.Changes == nil {
			return nil, errNoChanges
		}
		if src.Changes.Style != spec.ChangesUpdatedSince {
			return nil, errChangesStyle
		}
		return src.Changes.Listing(), nil
	}
	if src.FirstCopy == nil {
		return nil, errNoFirstCopy
	}
	return src.FirstCopy, nil
}

// fetch reads one page. A 429 is waited out when the wait is short, up to a few times; a longer one
// is handed back as a wait the row is deferred by. The call itself paces against the tenant's budget.
func (r *Runner) fetch(ctx context.Context, row store.SyncRow, lst *spec.Listing, cursor string) (graphPage, error) {
	cursor = listingCursor(lst, cursor)
	req := graphRequest(lst, cursor)
	vars := cursorVars(lst, cursor)
	for waits := 0; ; waits++ {
		res, err := r.cfg.Caller.Do(ctx, row.Integration, row.Tenant, req, vars)
		if err != nil {
			return graphPage{}, callFailure(err)
		}
		if res.Status != http.StatusTooManyRequests {
			return pageFromAnswer(res, lst)
		}
		d := retryWait(res.Header.Get("Retry-After"))
		if d > inlineWaitCap || waits >= maxInlineWaits {
			return graphPage{}, &waitError{err: errThrottled, wait: d}
		}
		if err := r.cfg.Sleep(ctx, d); err != nil {
			return graphPage{}, err
		}
	}
}

// cursorVars are the placeholder values a listing request is called with. A single-object listing
// carries no cursor variable.
func cursorVars(lst *spec.Listing, cursor string) map[string]string {
	if lst.Page.Style == spec.PageSingle {
		return map[string]string{}
	}
	return map[string]string{spec.VarCursor: cursor}
}

// retryWait is how long a 429 asks to wait: its Retry-After seconds, or a second when it names none.
func retryWait(header string) time.Duration {
	secs, err := strconv.Atoi(header)
	if err != nil || secs <= 0 {
		return baseBackoff
	}
	return min(time.Duration(secs)*time.Second, maxBackoff)
}

// callFailure sorts a failure to call the service. A connection that needs the owner to sign in again,
// or has no key yet, stops the copy until then; a removed connection or an integration with no
// connection settings can never work; the rest may clear.
func callFailure(err error) error {
	switch {
	case errors.Is(err, connections.ErrNeedsReauth), errors.Is(err, connections.ErrNoConnection):
		return fmt.Errorf("%w: %w", errStopped, err)
	case errors.Is(err, connections.ErrRemoved), errors.Is(err, connections.ErrNotConfigured):
		return permanent(err)
	}
	return err
}

// savePage writes every record of a page, and its children, in one transaction as the service role.
// The version guard of Apply keeps a row that an event already made newer.
func (r *Runner) savePage(ctx context.Context, row store.SyncRow, src spec.Source, items []any) error {
	session, err := loadSession(ctx, r.cfg.Values, src, row.Tenant)
	if err != nil {
		return err
	}
	tx, err := r.cfg.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE service_role"); err != nil {
		return err
	}
	target := Target{Schema: r.cfg.Schema, Table: row.Table}
	for _, node := range items {
		if err := applyNode(ctx, tx, target, src, Incoming{Tenant: row.Tenant, Session: session}, node); err != nil {
			return nodeFailure(err)
		}
	}
	return tx.Commit(ctx)
}

// applyNode saves one listed record. base carries the tenant and its session values.
func applyNode(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, base Incoming, node any) error {
	in := base
	in.Object = node
	if src.Columns.Version != "" {
		v, ok := spec.Get(node, src.Version.Path)
		if !ok || v == nil {
			return errNoVersion
		}
		in.Version = v
	}
	_, err := Apply(ctx, tx, target, src, in)
	return err
}

// nodeFailure marks a record that cannot be saved as it is (no id, no version, bad data) permanent.
func nodeFailure(err error) error {
	if errors.Is(err, errNoID) || errors.Is(err, errNoVersion) {
		return permanent(err)
	}
	return dbFailure(err)
}
