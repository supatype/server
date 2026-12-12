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
	// Schema is the schema the model tables live in. Empty means public.
	Schema string
	// Limit is how many tenants are copied at once; Lease is see DefaultCopyLease.
	Limit int
	Lease time.Duration
	Now   func() time.Time
	// Sleep waits d or until ctx ends. Nil sleeps for real; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	Log   *logrus.Entry
}

// Runner copies every row of an outside service into the model tables the first time a tenant
// connects. It keeps its place in integrations.sync_state, so a restart picks up at the last saved
// page.
type Runner struct {
	cfg RunnerConfig
}

// NewRunner fills the defaults of a RunnerConfig.
func NewRunner(cfg RunnerConfig) *Runner {
	if cfg.Limit <= 0 {
		cfg.Limit = DefaultCopyLimit
	}
	if cfg.Lease <= 0 {
		cfg.Lease = DefaultCopyLease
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
	tables := r.copyTables(integration)
	if len(tables) == 0 {
		return
	}
	if err := r.cfg.Store.EnsureSyncState(ctx, integration, tenant, tables); err != nil {
		r.cfg.Log.WithFields(logrus.Fields{"integration": integration, "tenant": tenant, "status": "unrecorded"}).
			Error("the first copy could not be scheduled")
	}
}

// copyTables lists, in name order, the tables of an integration whose first copy this server can run.
// A page style that is not built is logged and left out.
func (r *Runner) copyTables(integration string) []string {
	var tables []string
	for table, src := range r.cfg.Set().SourcesFor(integration) {
		switch {
		case src.FirstCopy == nil:
		case src.FirstCopy.Page.Style != spec.PageGraphQLCursor:
			r.cfg.Log.Infof("integration %s: %s is not available in this server", integration, src.FirstCopy.Page.Style)
		default:
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	return tables
}

// Tick runs the due copies when this replica holds the leader lock, and reports whether it did. Each
// round takes one copy per tenant and runs those side by side; rounds go on until nothing is due, so
// a tenant with several models is copied one model after another and never two at once.
func (r *Runner) Tick(ctx context.Context) (bool, error) {
	return r.cfg.Store.WithLeader(ctx, r.drain)
}

func (r *Runner) drain(ctx context.Context) error {
	for ctx.Err() == nil {
		rows, err := r.cfg.Store.ClaimSync(ctx, r.cfg.Limit, r.cfg.Lease)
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
	pages, err := r.copyRow(ctx, row)
	if ctx.Err() != nil {
		return
	}
	r.settle(ctx, row, pages, err)
}

func (r *Runner) rowLog(row store.SyncRow, pages int, status string) *logrus.Entry {
	return r.cfg.Log.WithFields(logrus.Fields{
		"integration": row.Integration, "tenant": row.Tenant, "model": row.Table, "pages": pages, "status": status,
	})
}

// settle stores the outcome of a copy. A refused key stops the tenant's copy and leaves it due for
// after the next sign-in. A failure that cannot clear, or one that kept coming back, marks the row
// failed with the reason; a failure that may clear is retried after a backoff. A page saved since the
// last failure restarts the count.
func (r *Runner) settle(ctx context.Context, row store.SyncRow, pages int, err error) {
	attempts := row.Attempts
	if pages > 0 {
		attempts = 0
	}
	status, serr := r.outcome(ctx, row, attempts, err)
	if serr != nil {
		r.rowLog(row, pages, "unrecorded").Error("the first copy's outcome could not be stored")
		return
	}
	r.rowLog(row, pages, status).Info("first copy pass ended")
}

// outcome writes what a pass led to and names it for the log.
func (r *Runner) outcome(ctx context.Context, row store.SyncRow, attempts int, err error) (string, error) {
	var we *waitError
	switch {
	case err == nil:
		return "done", r.cfg.Store.FinishSync(ctx, row.SyncKey)
	case errors.Is(err, errStopped):
		return "stopped", r.deferTo(ctx, row, r.cfg.Now().Add(reauthDelay), attempts, err)
	case isPermanent(err):
		return "failed", r.cfg.Store.FailSync(ctx, row.SyncKey, reasonOf(err))
	case errors.As(err, &we):
		return "waiting", r.deferTo(ctx, row, r.cfg.Now().Add(delayFor(attempts, err)), attempts, err)
	case attempts+1 >= maxCopyAttempts:
		reason := "gave up after " + strconv.Itoa(attempts+1) + " attempts: " + reasonOf(err)
		return "failed", r.cfg.Store.FailSync(ctx, row.SyncKey, reason)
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
	cursor, pages := row.Cursor, 0
	for {
		page, err := r.fetch(ctx, row, lst, cursor)
		if err != nil {
			return pages, err
		}
		if err := r.savePage(ctx, row, src, page.items); err != nil {
			return pages, err
		}
		pages++
		if !page.more {
			return pages, nil
		}
		if page.end == "" || page.end == cursor {
			return pages, permanent(errCursorStuck)
		}
		cursor = page.end
		if err := r.cfg.Store.SaveSyncProgress(ctx, row.SyncKey, cursor); err != nil {
			return pages, err
		}
	}
}

// listing finds the model's first copy in the manifest being served and returns the source as the
// list reads it. A model that lost its first copy, or one whose page style is not built, or one whose
// version cannot be read from a list record (so an older record could replace a newer row), is a
// failure no retry cures.
func (r *Runner) listing(row store.SyncRow) (spec.Source, *spec.Listing, error) {
	src, ok := r.cfg.Set().SourcesFor(row.Integration)[row.Table]
	if !ok || src.FirstCopy == nil {
		return spec.Source{}, nil, permanent(errNoFirstCopy)
	}
	lst := src.FirstCopy
	if lst.Page.Style != spec.PageGraphQLCursor {
		return spec.Source{}, nil, permanent(errPageStyle)
	}
	shaped := shapedBy(src, lst.Shape)
	if shaped.Columns.Version != "" && (shaped.Version == nil || shaped.Version.Path == "") {
		return spec.Source{}, nil, permanent(errNoListVersion)
	}
	return shaped, lst, nil
}

// fetch reads one page. A 429 is waited out when the wait is short, up to a few times; a longer one
// is handed back as a wait the row is deferred by. The call itself paces against the tenant's budget.
func (r *Runner) fetch(ctx context.Context, row store.SyncRow, lst *spec.Listing, cursor string) (graphPage, error) {
	req := graphRequest(lst, cursor)
	vars := map[string]string{spec.VarCursor: cursor}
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
		if err := applyNode(ctx, tx, target, src, row.Tenant, node); err != nil {
			return nodeFailure(err)
		}
	}
	return tx.Commit(ctx)
}

func applyNode(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, tenant string, node any) error {
	in := Incoming{Tenant: tenant, Object: node}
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
