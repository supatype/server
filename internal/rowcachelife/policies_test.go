package rowcachelife

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/rowcache"
	"github.com/supatype/server/internal/tablefeed"
)

// catalogueDB is the reconcile database that also answers the policy reader's catalogue queries, with an
// empty catalogue and a fingerprint the test can change, and counts the reads it was asked for.
type catalogueDB struct {
	*database
	mu           sync.Mutex
	fingerprint  string
	failWith     error
	refused      int
	reads        int
	fingerprints int
}

func newCatalogueDB() *catalogueDB { return &catalogueDB{database: newDatabase(), fingerprint: "fp1"} }

func (c *catalogueDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "unnest") || strings.Contains(sql, "rowcache_") {
		return c.database.Query(ctx, sql, args...)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failWith != nil {
		c.refused++
		return nil, c.failWith
	}
	switch {
	case strings.Contains(sql, "pg_constraint k WHERE k.contype = 'f')"):
		c.fingerprints++
		return &rows{data: [][]any{{c.fingerprint}}}, nil
	case strings.Contains(sql, "i.inhparent = c.oid"):
		c.reads++
	}
	return &rows{}, nil
}

func (c *catalogueDB) setFingerprint(fp string) { c.mu.Lock(); c.fingerprint = fp; c.mu.Unlock() }
func (c *catalogueDB) fail(err error)           { c.mu.Lock(); c.failWith = err; c.mu.Unlock() }
func (c *catalogueDB) refusals() int            { c.mu.Lock(); defer c.mu.Unlock(); return c.refused }
func (c *catalogueDB) policyReads() int         { c.mu.Lock(); defer c.mu.Unlock(); return c.reads }
func (c *catalogueDB) fingerprintReads() int    { c.mu.Lock(); defer c.mu.Unlock(); return c.fingerprints }

func withPolicies(h *holder, db *catalogueDB, feed tablefeed.Source) *Lifecycle {
	return New(Config{
		Manifests:        h,
		DB:               func() rowcache.DB { return db },
		Schema:           func() string { return "public" },
		Database:         "postgres",
		Feed:             feed,
		Every:            time.Hour,
		PolicyCheckEvery: 5 * time.Millisecond,
		Retry:            rowcache.Backoff{First: time.Millisecond, Max: 5 * time.Millisecond, Attempts: 5},
		FeedTiming:       tablefeed.Timing{RetryFirst: time.Millisecond, RetryMax: 5 * time.Millisecond, Rand: func() float64 { return 0 }},
	}, false, true)
}

func TestTheResponseCacheHasATrackerOnlyWhenTheDatabaseIsNamed(t *testing.T) {
	h := &holder{m: declaring()}
	if lc := withPolicies(h, newCatalogueDB(), nil); lc.Tracker() == nil {
		t.Error("a lifecycle with a database name has no tracker")
	}
	if lc := lifecycleFor(h, newDatabase(), ""); lc.Tracker() != nil {
		t.Error("a lifecycle with no database name has a tracker to listen for nothing")
	}
}

// Defaults: a lifecycle built with no timings paces itself the way a running server does.
func TestZeroTimingsFallBackToTheServersOwn(t *testing.T) {
	lc := New(Config{Manifests: &holder{m: declaring()}}, false, true)
	if lc.cfg.Every != rowcache.DefaultEvery || lc.cfg.PolicyCheckEvery != defaultPolicyCheck || lc.cfg.FeedTiming.RetryFirst != tablefeed.DefaultTiming.RetryFirst {
		t.Errorf("defaults not applied: %+v", lc.cfg)
	}
}

// The policies are read when the lifecycle starts, with nobody asking, and again for a manifest that goes live.
func TestThePoliciesAreReadAtBootAndWhenAManifestGoesLive(t *testing.T) {
	db := newCatalogueDB()
	h := &holder{m: declaring("company")}
	lc := withPolicies(h, db, nil)
	start(t, lc)
	eventually(t, "the policies to be read at boot", func() bool { return db.policyReads() >= 1 })
	if changed, _ := lc.Tracker().PoliciesChanged(context.Background(), db); changed {
		t.Error("the picture read at boot is already out of date")
	}

	before := db.policyReads()
	h.Install(declaring("company", "job_post"))
	eventually(t, "the policies to be read for the new manifest", func() bool { return db.policyReads() > before })
}

// A policy changed by hand is noticed by the fingerprint, and only then is the catalogue read in full.
func TestAChangedFingerprintCausesAReadAndAQuietOneDoesNot(t *testing.T) {
	db := newCatalogueDB()
	h := &holder{m: declaring()}
	start(t, withPolicies(h, db, nil))
	eventually(t, "the boot read", func() bool { return db.policyReads() >= 1 })
	eventually(t, "the fingerprint to be compared", func() bool { return db.fingerprintReads() >= 4 })
	settled := db.policyReads()
	time.Sleep(60 * time.Millisecond)
	if got := db.policyReads(); got != settled {
		t.Fatalf("%d full reads with the catalogue unchanged, want %d", got, settled)
	}

	db.setFingerprint("fp2")
	eventually(t, "a changed catalogue to be read again", func() bool { return db.policyReads() > settled })
}

// The full read happens on its own schedule too, even when the fingerprint never moves.
func TestThePoliciesAreReadInFullOnTheFullSchedule(t *testing.T) {
	db := newCatalogueDB()
	lc := withPolicies(&holder{m: declaring()}, db, nil)
	lc.cfg.Every = 10 * time.Millisecond
	lc.cfg.PolicyCheckEvery = time.Hour
	start(t, lc)
	eventually(t, "scheduled full reads", func() bool { return db.policyReads() >= 3 })
}

// A catalogue that cannot be read leaves the lifecycle running: the reads fail and are tried again.
func TestAFailingCatalogueDoesNotStopTheWorker(t *testing.T) {
	db := newCatalogueDB()
	lc := withPolicies(&holder{m: declaring()}, db, nil)
	start(t, lc)
	eventually(t, "the boot read", func() bool { return db.policyReads() >= 1 })

	db.fail(errors.New("catalogue unreachable"))
	db.setFingerprint("fp2")
	eventually(t, "the fingerprint check to meet the failure", func() bool { return db.refusals() >= 3 })
	asked := db.refusals()
	lc.refreshPolicies(context.Background())
	if db.refusals() <= asked {
		t.Error("a forced read never reached the failing catalogue")
	}
	settled := db.policyReads()

	db.fail(nil)
	eventually(t, "the worker to recover and read what changed", func() bool { return db.policyReads() > settled })
}

// With no database to read, nothing is queried and nothing panics.
func TestNoDatabaseMeansNoPolicyReads(t *testing.T) {
	db := newCatalogueDB()
	lc := withPolicies(&holder{m: declaring()}, db, nil)
	lc.cfg.DB = func() rowcache.DB { return nil }
	ctx := context.Background()
	lc.refreshPolicies(ctx)
	lc.refreshIfChanged(ctx)
	if db.policyReads() != 0 || db.fingerprintReads() != 0 {
		t.Error("a catalogue was read with no database")
	}

	lc.cfg.DB = nil
	if lc.database() != nil {
		t.Error("a lifecycle with no DB function resolved a database")
	}
}

// The feed is subscribed on the project keyspace, so the response cache can learn of a write.
func TestTheFeedIsSubscribedWhenAKeyspaceIsGiven(t *testing.T) {
	ks := keyspacetest.New()
	start(t, withPolicies(&holder{m: declaring()}, newCatalogueDB(), ks))
	eventually(t, "the subscription", func() bool { return ks.Subscribers(tablefeed.Channel) == 1 })
}

// No keyspace, no subscription, and the tracker says the feed is down rather than guessing.
func TestWithoutAKeyspaceTheFeedStaysDown(t *testing.T) {
	lc := withPolicies(&holder{m: declaring()}, newCatalogueDB(), nil)
	start(t, lc)
	if lc.Tracker().Feed().Live() {
		t.Error("a feed with no subscription is live")
	}
}

// A burst of installs is one read: the refresh signal has one slot and a full slot is not waited on.
func TestAManifestInstallNeverWaitsOnAPendingRefresh(t *testing.T) {
	lc := withPolicies(&holder{m: declaring()}, newCatalogueDB(), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5 {
			lc.manifestInstalled(context.Background())()
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("an install blocked on a refresh nobody had taken yet")
	}
	if len(lc.refresh) != 1 {
		t.Errorf("%d refreshes pending, want one", len(lc.refresh))
	}
}

// The admin API's PATCH reconciles the set it names, in the lifecycle's turn.
func TestPassReconcilesTheSetItIsGiven(t *testing.T) {
	db := newDatabase()
	lc := lifecycleFor(&holder{m: declaring()}, db, "")
	out, err := lc.Pass(context.Background(), "app", []string{"company"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Registered, ",") != "company" {
		t.Errorf("outcome = %+v, want company registered", out)
	}
	if got := db.lastSchema(); got != "app" {
		t.Errorf("reconciled in schema %q, want the one the caller named", got)
	}
}
