package tablefeed

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
)

// catalogueRows is a result set of text columns, with the failures a driver can produce.
type catalogueRows struct {
	data    [][]string
	i       int
	scanErr error
	err     error
}

func (r *catalogueRows) Next() bool { r.i++; return r.i <= len(r.data) }
func (r *catalogueRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	for i, v := range r.data[r.i-1] {
		*(dest[i].(*string)) = v
	}
	return nil
}
func (r *catalogueRows) Close()                                       {}
func (r *catalogueRows) Err() error                                   { return r.err }
func (r *catalogueRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *catalogueRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *catalogueRows) Values() ([]any, error)                       { return nil, nil }
func (r *catalogueRows) RawValues() [][]byte                          { return nil }
func (r *catalogueRows) Conn() *pgx.Conn                              { return nil }

// catalogue answers the policy reader's queries from a script. A query it has no answer for returns no rows.
type catalogue struct {
	answers map[string][][]string
	// failQuery makes the query with this text fail; failScan and failRows make its result fail to scan or to end.
	failQuery, failScan, failRows string
	asked                         []string
}

func (c *catalogue) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	c.asked = append(c.asked, sql)
	if sql == c.failQuery {
		return nil, errors.New("query refused")
	}
	r := &catalogueRows{data: c.answers[sql]}
	if sql == c.failScan {
		r.scanErr = errors.New("scan refused")
	}
	if sql == c.failRows {
		r.err = errors.New("rows broke")
	}
	return r, nil
}

// project is a catalogue of three tables: job_post's policy reads company, a view-reading table depends
// on everything, and a table whose policy calls an unvetted function does too.
func project() *catalogue {
	return &catalogue{answers: map[string][][]string{
		fingerprintSQL: {{"fp1"}},
		baseTablesSQL:  {{"public", "company"}, {"public", "job_post"}, {"public", "audit"}, {"public", "plain"}, {"public", "secret"}},
		columnsSQL:     {{"public", "job_post", "id"}, {"public", "job_post", "company_id"}, {"public", "company", "id"}},
		foreignKeysSQL: {{"public", "job_post", "public", "company"}},
		policyRelationsSQL: {
			{"public", "job_post", "public", "company", "r"},
			{"public", "audit", "public", "company_view", "v"},
		},
		policyCallsSQL: {
			{"public", "secret", "public", "can_see"}, // not a claim function: secret may read anything
			{"public", "plain", "auth", "uid"},        // a claim function reads no table
		},
		maskedTablesSQL: {{"public", "not_in_known"}},
	}}
}

func TestRefreshReadsTheCatalogueIntoOnePicture(t *testing.T) {
	var p Policies
	if p.Loaded() {
		t.Fatal("loaded before any read")
	}
	if err := p.Refresh(context.Background(), project()); err != nil {
		t.Fatal(err)
	}
	if !p.Loaded() {
		t.Fatal("not loaded after a read")
	}

	keys, everything, ok := p.Resolve([]string{"public.job_post"})
	if !ok || everything || strings.Join(keys, ",") != "public.company,public.job_post" {
		t.Errorf("job_post resolves to %v everything=%v ok=%v, want itself and company", keys, everything, ok)
	}
	if _, everything, ok := p.Resolve([]string{"public.secret"}); !ok || !everything {
		t.Errorf("secret calls an unvetted function, want everything: everything=%v ok=%v", everything, ok)
	}
	if _, everything, ok := p.Resolve([]string{"public.audit"}); !ok || !everything {
		t.Errorf("audit's policy reads a view, want everything: everything=%v ok=%v", everything, ok)
	}
	if _, everything, ok := p.Resolve([]string{"public.plain"}); !ok || everything {
		t.Errorf("plain's policy only reads claims, want not everything: everything=%v ok=%v", everything, ok)
	}
	if _, _, ok := p.Resolve([]string{"public.nope"}); ok {
		t.Error("a table the database does not have resolved")
	}
	if _, _, ok := (&Policies{}).Resolve([]string{"public.company"}); ok {
		t.Error("a policy picture never read resolved a table")
	}
}

func TestCheckRefusesWhatTheCatalogueDoesNotAccountFor(t *testing.T) {
	var p Policies
	if err := p.Refresh(context.Background(), project()); err != nil {
		t.Fatal(err)
	}
	if _, _, reason := p.Check("public", Read{Table: "job_post", Columns: []ColumnUse{{Table: "job_post", Name: "id"}}}); reason != "" {
		t.Errorf("a plain read of a real column was refused: %q", reason)
	}
	if _, _, reason := p.Check("public", Read{Table: "job_post", Columns: []ColumnUse{{Table: "job_post", Name: "slug"}}}); reason != ReasonUnknownColumn {
		t.Errorf("a computed field: reason = %q", reason)
	}
	if _, _, reason := p.Check("public", Read{Table: "plain", Embeds: []Embed{{Parent: "plain", Table: "company"}}}); reason != ReasonUnresolvedRelationship {
		t.Errorf("an embed with no foreign key: reason = %q", reason)
	}
}

// maskedCatalogue reports a column read restriction on audit whenever the reader asks for the
// labels that carry it.
type maskedCatalogue struct{ *catalogue }

func (m *maskedCatalogue) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "MASK READ") {
		return &catalogueRows{data: [][]string{{"public", "audit"}}}, nil
	}
	return m.catalogue.Query(ctx, sql, args...)
}

func TestFingerprintTracksPoliciesGrantsAndLabels(t *testing.T) {
	for _, part := range []string{"polroles", "polpermissive", "polcmd", "relrowsecurity", "relacl", "attacl", "pg_seclabel"} {
		if !strings.Contains(fingerprintSQL, part) {
			t.Errorf("the catalogue fingerprint leaves out %s", part)
		}
	}
}

func TestATableWithARestrictedColumnIsNotCached(t *testing.T) {
	var p Policies
	if err := p.Refresh(context.Background(), &maskedCatalogue{catalogue: project()}); err != nil {
		t.Fatal(err)
	}
	if _, _, reason := p.Check("public", Read{Table: "audit"}); reason != "invalidation_restricted_field" {
		t.Errorf("reason = %q, want the restricted-field reason", reason)
	}
}

func TestAnAnswerMovesWhenThePolicyFingerprintChanges(t *testing.T) {
	tr := liveTracker(t)
	cat := project()
	ctx := context.Background()
	if err := tr.RefreshPolicies(ctx, cat); err != nil {
		t.Fatal(err)
	}
	before, reason := tr.Dependencies("public", rd("plain"))
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	cat.answers[fingerprintSQL] = [][]string{{"fp2"}}
	if err := tr.RefreshPolicies(ctx, cat); err != nil {
		t.Fatal(err)
	}
	after, reason := tr.Dependencies("public", rd("plain"))
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if after == before {
		t.Error("a policy fingerprint change left the cached answer's key unchanged")
	}
}

// What a stale picture is compared against: the fingerprint the picture was read from.
func TestChangedComparesTheFingerprint(t *testing.T) {
	ctx := context.Background()
	var p Policies
	if changed, err := p.Changed(ctx, project()); err != nil || !changed {
		t.Fatalf("with nothing read yet: changed=%v err=%v, want changed", changed, err)
	}
	cat := project()
	if err := p.Refresh(ctx, cat); err != nil {
		t.Fatal(err)
	}
	if changed, err := p.Changed(ctx, cat); err != nil || changed {
		t.Errorf("an unchanged catalogue: changed=%v err=%v", changed, err)
	}
	cat.answers[fingerprintSQL] = [][]string{{"fp2"}}
	if changed, err := p.Changed(ctx, cat); err != nil || !changed {
		t.Errorf("a changed catalogue: changed=%v err=%v", changed, err)
	}
	cat.failQuery = fingerprintSQL
	if changed, err := p.Changed(ctx, cat); err == nil || changed {
		t.Errorf("an unreadable catalogue: changed=%v err=%v, want the error and no change claimed", changed, err)
	}
}

// Every query of a read can fail, in three ways, and each failure leaves the picture that was there.
func TestARefreshThatFailsKeepsThePictureInPlace(t *testing.T) {
	ctx := context.Background()
	steps := []struct{ name, sql string }{
		{"fingerprinting", fingerprintSQL},
		{"reading base tables", baseTablesSQL},
		{"reading columns", columnsSQL},
		{"reading foreign keys", foreignKeysSQL},
		{"reading what row policies read", policyRelationsSQL},
		{"reading what row policies call", policyCallsSQL},
		{"reading masked tables", maskedTablesSQL},
	}
	for _, step := range steps {
		for _, mode := range []string{"query", "scan", "rows"} {
			t.Run(step.name+" "+mode, func(t *testing.T) {
				var p Policies
				good := project()
				if err := p.Refresh(ctx, good); err != nil {
					t.Fatal(err)
				}
				bad := project()
				switch mode {
				case "query":
					bad.failQuery = step.sql
				case "scan":
					bad.failScan = step.sql
				case "rows":
					bad.failRows = step.sql
				}
				bad.answers[step.sql] = [][]string{append([]string(nil), good.answers[step.sql][0]...)}
				err := p.Refresh(ctx, bad)
				if err == nil || !strings.Contains(err.Error(), step.name) {
					t.Fatalf("err = %v, want one that says %q", err, step.name)
				}
				if _, _, ok := p.Resolve([]string{"public.job_post"}); !ok {
					t.Error("a failed read removed the picture that was in place")
				}
			})
		}
	}
}

// pooled is a querier that can also open a transaction, as a pool can.
type pooled struct {
	*catalogue
	beginErr error
	opts     pgx.TxOptions
	rolled   atomic.Int32
}

func (p *pooled) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	if p.beginErr != nil {
		return nil, p.beginErr
	}
	p.opts = opts
	return &snapshotTx{catalogue: p.catalogue, rolled: &p.rolled}, nil
}

type snapshotTx struct {
	pgx.Tx
	*catalogue
	rolled *atomic.Int32
}

func (t *snapshotTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return t.catalogue.Query(ctx, sql, args...)
}
func (t *snapshotTx) Rollback(context.Context) error { t.rolled.Add(1); return nil }

func TestARefreshReadsInOneReadOnlyRepeatableReadTransaction(t *testing.T) {
	var p Policies
	pool := &pooled{catalogue: project()}
	if err := p.Refresh(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if pool.opts.IsoLevel != pgx.RepeatableRead || pool.opts.AccessMode != pgx.ReadOnly {
		t.Errorf("transaction options = %+v, want repeatable read and read only", pool.opts)
	}
	if got := pool.rolled.Load(); got != 1 {
		t.Errorf("the snapshot transaction was ended %d times, want once", got)
	}
	if len(pool.asked) != 7 {
		t.Errorf("%d queries ran inside the snapshot, want all 7", len(pool.asked))
	}
}

func TestARefreshThatCannotStartASnapshotSaysSo(t *testing.T) {
	var p Policies
	pool := &pooled{catalogue: project(), beginErr: errors.New("pool exhausted")}
	err := p.Refresh(context.Background(), pool)
	if err == nil || !strings.Contains(err.Error(), "starting a snapshot") {
		t.Errorf("err = %v, want one that says the snapshot could not start", err)
	}
	if p.Loaded() {
		t.Error("a picture was kept from a read that never began")
	}
}

// ─── the tracker's own entry points ──────────────────────────────────────────

func TestTheTrackerReadsAndRechecksThePolicies(t *testing.T) {
	ctx := context.Background()
	tr := NewTracker("postgres")
	cat := project()
	if changed, err := tr.PoliciesChanged(ctx, cat); err != nil || !changed {
		t.Fatalf("before any read: changed=%v err=%v", changed, err)
	}
	if err := tr.RefreshPolicies(ctx, cat); err != nil {
		t.Fatal(err)
	}
	if changed, err := tr.PoliciesChanged(ctx, cat); err != nil || changed {
		t.Errorf("after a read: changed=%v err=%v", changed, err)
	}
	if tr.Feed() == nil {
		t.Error("the tracker has no feed")
	}
}

func TestTheTrackerSubscribesItsFeedToTheSource(t *testing.T) {
	ks := keyspacetest.New()
	tr := NewTracker("postgres")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); tr.Run(ctx, ks, fastTiming()) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the subscription", func() bool { return ks.Subscribers(Channel) == 1 })
	ks.PublishPayload(Channel, msg("postgres", "e1", 1, 1000, false))
	waitFor(t, "the tracker's feed to go live", tr.Feed().Live)
}

// The feed can go quiet between the check that it is live and the read of its part. The answer must
// then bypass the cache rather than carry a part nobody can vouch for.
func TestAFeedThatDiesWhileAnAnswerIsKeyedBypasses(t *testing.T) {
	tr := liveTracker(t)
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	tr.feed.now = func() time.Time {
		if calls.Add(1) <= 1 {
			return base
		}
		return base.Add(time.Hour)
	}
	tr.feed.mu.Lock()
	tr.feed.lastAt = base
	tr.feed.mu.Unlock()
	if part, reason := tr.Dependencies("public", rd("plain")); part != "" || reason != ReasonFeedDown {
		t.Errorf("got %q, %q; want the feed-down reason", part, reason)
	}
}

// Past maxVersions distinct tables the counts start again and the generation moves, so no answer
// keyed before still matches.
func TestTooManyDistinctTablesMovesTheGenerationAndRestartsTheCounts(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.t0")

	tables := make([]string, maxVersions+1)
	for i := range tables {
		tables[i] = Key("public", "t"+strconv.Itoa(i))
	}
	f.Message(msg("postgres", "e1", 2, 1000, false, tables...))
	if after := part(t, f, "public.t0"); after == before {
		t.Error("the part did not move after the counts overflowed")
	}
	if n := len(f.versions); n > maxVersions {
		t.Errorf("%d counts kept, want at most %d", n, maxVersions)
	}
}

// A table name that does not read as schema.table may be any table, so every part moves.
func TestAnUnreadableTableNameInAMessageMovesEveryPart(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Message(msg("postgres", "e1", 2, 1000, false, "not a qualified name"))
	if after := part(t, f, "public.company"); after == before {
		t.Error("a name nobody could read left every answer standing")
	}
}
