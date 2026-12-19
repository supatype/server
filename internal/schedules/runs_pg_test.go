package schedules

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules/spec"
	"github.com/supatype/server/internal/serverdb"
)

// scratchRunPool creates a throwaway database with the integrations schema and migrations, matching
// the production server's own login. It skips when SUPATYPE_TEST_DSN is not set.
func scratchRunPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run the job history tests against Postgres")
	}
	name := fmt.Sprintf("st_job_runs_%d", time.Now().UnixNano())
	adminExec(t, dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { adminExec(t, dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := pgxpool.New(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, sql := range []string{
		`do $$ declare r text; begin foreach r in array array['anon','authenticated','service_role'] loop
			if not exists (select 1 from pg_roles where rolname = r) then execute format('create role %I nologin', r); end if;
		end loop; end $$`,
		`create schema integrations`,
	} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	set, err := store.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := serverdb.Migrate(context.Background(), pool, set); err != nil {
		t.Fatal(err)
	}
	return pool
}

func adminExec(t *testing.T, dsn string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	for _, sql := range stmts {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// A run recorded by one server process is still the job's last run, and still in its history, when a
// fresh service starts on the same database.
func TestStoredRunSurvivesRestart(t *testing.T) {
	pool := scratchRunPool(t)
	ctx := context.Background()
	manifest := func() *proxy.RouteManifest {
		return &proxy.RouteManifest{Schedules: map[string]spec.Schedule{"poll": {Function: "poll-stock", Every: 60}}}
	}
	clk := &clock{t: at(t, "2026-12-12T10:00:30Z")}
	lease := &fakeLease{alive: true}
	leader := &fakeLeader{lease: lease}
	invoker := &fakeInvoker{result: Result{Outcome: OutcomeOK}}
	svc := New(Deps{
		Manifest: manifest, Leader: leader, Invoker: invoker, Now: clk.Now,
		Runs: NewPgRunStore(pool),
	})
	svc.Step(ctx) // take the lease, next run 10:01:00
	clk.Advance(30 * time.Second)
	svc.Step(ctx)
	svc.wg.Wait()

	// A fresh process with an empty in-memory results map and a new store wrapper on the same database.
	restartedInvoker := &fakeInvoker{result: Result{Outcome: OutcomeError, Reason: "should not be called"}}
	restarted := New(Deps{
		Manifest: manifest,
		Leader:   &fakeLeader{lease: &fakeLease{alive: true}},
		Invoker:  restartedInvoker,
		Now:      clk.Now,
		Runs:     NewPgRunStore(pool),
	})
	listing := restarted.Listing()
	last := jobByName(t, listing, "poll").Last
	if last == nil {
		t.Fatal("after restart the last run is missing")
	}
	if last.Outcome != OutcomeOK || last.Trigger != TriggerTimer || !last.At.Equal(at(t, "2026-12-12T10:01:00Z")) {
		t.Errorf("last run after restart = %+v", last)
	}
	runs, err := restarted.Runs(ctx, "poll", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("stored history has %d runs, want 1: %+v", len(runs), runs)
	}
	got := runs[0]
	if got.Status != OutcomeOK || got.Trigger != TriggerTimer || !got.StartedAt.Equal(at(t, "2026-12-12T10:01:00Z")) || got.FinishedAt == nil || got.JobName != "poll" {
		t.Errorf("stored run = %+v", got)
	}
	if len(restartedInvoker.made()) != 0 {
		t.Error("reading history called the job function")
	}
}

func TestPgRunStoreRecordsEveryRunStateAndPrunesOnlyFinished(t *testing.T) {
	pool := scratchRunPool(t)
	ctx := context.Background()
	dsn := scratchRunDSN(t, pool)
	opened, err := OpenPgRunStore(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPgRunStore: %v", err)
	}
	opened.pool.Close()
	if _, err := OpenPgRunStore(ctx, ""); err == nil {
		t.Error("OpenPgRunStore with no DSN succeeded, want an error")
	}

	store := NewPgRunStore(pool)
	base := at(t, "2026-12-12T10:00:00Z")
	idDefault, err := store.StartRun(ctx, "poll", TriggerTimer, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, idDefault, base.Add(2*time.Second), Result{}, 2000); err != nil {
		t.Fatal(err)
	}
	last, err := store.LastRun(ctx, "poll")
	if err != nil || last == nil {
		t.Fatalf("LastRun = %+v, %v", last, err)
	}
	if last.Outcome != OutcomeError || last.Trigger != TriggerTimer || !last.At.Equal(base) || last.DurationMs != 2000 || last.Status != 0 || last.Reason != "" {
		t.Errorf("last run with an empty outcome = %+v, want error with no status or reason", last)
	}

	idRejected, err := store.StartRun(ctx, "poll", TriggerManual, base.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, idRejected, base.Add(time.Minute+time.Second), Result{Outcome: OutcomeRejected, Status: 403, Reason: "the function refused"}, 40); err != nil {
		t.Fatal(err)
	}
	last, err = store.LastRun(ctx, "poll")
	if err != nil || last == nil {
		t.Fatalf("LastRun after rejection = %+v, %v", last, err)
	}
	if last.Outcome != OutcomeRejected || last.Status != 403 || last.Reason != "the function refused" || last.DurationMs != 40 {
		t.Errorf("last run after rejection = %+v", last)
	}

	if err := store.RecordSkipped(ctx, "poll", TriggerTimer, base.Add(2*time.Minute), "the previous run is still going"); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(ctx, "poll", 10, 0)
	if err != nil || len(runs) != 3 {
		t.Fatalf("Runs = %+v, %v, want 3 rows", runs, err)
	}
	if runs[0].Status != OutcomeSkipped || runs[0].Error != "the previous run is still going" || runs[0].FinishedAt == nil {
		t.Errorf("newest skipped run = %+v", runs[0])
	}
	if runs[1].Status != OutcomeRejected || runs[1].HTTPStatus == nil || *runs[1].HTTPStatus != 403 || runs[1].Error != "the function refused" {
		t.Errorf("rejected run = %+v", runs[1])
	}
	if runs[2].Status != OutcomeError || runs[2].HTTPStatus != nil || runs[2].Error != "" || runs[2].FinishedAt == nil {
		t.Errorf("defaulted failed run = %+v", runs[2])
	}
	page, err := store.Runs(ctx, "poll", 10, runs[0].ID)
	if err != nil || len(page) != 2 || page[0].ID != idRejected || page[1].ID != idDefault {
		t.Errorf("page before %d = %+v, %v, want the two older rows", runs[0].ID, page, err)
	}
	if missing, err := store.LastRun(ctx, "not-scheduled"); err != nil || missing != nil {
		t.Errorf("LastRun of a job with no history = %+v, %v, want nil, nil", missing, err)
	}

	runningID, err := store.StartRun(ctx, "poll", TriggerTimer, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PruneRuns(ctx, base.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	remaining, err := store.Runs(ctx, "poll", 10, 0)
	if err != nil || len(remaining) != 1 || remaining[0].ID != runningID || remaining[0].FinishedAt != nil || remaining[0].Status != "running" {
		t.Fatalf("after pruning = %+v, %v, want only the running row", remaining, err)
	}
}
