package serverdb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func oneFileSet(schema, body string) MigrationSet {
	return MigrationSet{Schema: schema, Files: fstest.MapFS{"0002_things.sql": {Data: []byte(body)}}}
}

func TestMigrateAppliesEachFileOnceAndRecordsItInTheLedger(t *testing.T) {
	pool := scratchPool(t)
	ctx := context.Background()
	mustExec(t, pool, "create schema feature")
	set := MigrationSet{Schema: "feature", Files: fstest.MapFS{
		"0002_things.sql": {Data: []byte("create table feature.things (id int primary key)")},
		"0003_more.sql":   {Data: []byte("create table feature.more (id int primary key)")},
	}}

	if err := Migrate(ctx, pool, set); err != nil {
		t.Fatalf("first run: %v", err)
	}
	// A second run finds both versions in the ledger: re-running either file would fail on the table.
	if err := Migrate(ctx, pool, set); err != nil {
		t.Fatalf("second run: %v", err)
	}
	var applied int
	if err := pool.QueryRow(ctx, "select count(*) from feature.schema_migrations").Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 2 {
		t.Errorf("ledger holds %d versions, want 2", applied)
	}
}

func TestMigrateAppliesOnlyTheFilesAddedSinceTheLastRun(t *testing.T) {
	pool := scratchPool(t)
	ctx := context.Background()
	mustExec(t, pool, "create schema feature")
	if err := Migrate(ctx, pool, oneFileSet("feature", "create table feature.things (id int)")); err != nil {
		t.Fatal(err)
	}
	set := MigrationSet{Schema: "feature", Files: fstest.MapFS{
		"0002_things.sql": {Data: []byte("create table feature.things (id int)")},
		"0003_more.sql":   {Data: []byte("create table feature.more (id int)")},
	}}
	if err := Migrate(ctx, pool, set); err != nil {
		t.Fatalf("a new file after an applied one: %v", err)
	}
	var tables int
	q := "select count(*) from information_schema.tables where table_schema = 'feature' and table_name in ('things', 'more')"
	if err := pool.QueryRow(ctx, q).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 2 {
		t.Errorf("%d tables, want 2", tables)
	}
}

func TestMigrateNeverCreatesTheSchemaItBelongsTo(t *testing.T) {
	pool := scratchPool(t)
	err := Migrate(context.Background(), pool, oneFileSet("absent", "select 1"))
	if !IsSchemaMissing(err) {
		t.Fatalf("want the missing-schema failure, got %v", err)
	}
	var exists bool
	if err := pool.QueryRow(context.Background(), "select exists (select 1 from pg_namespace where nspname = 'absent')").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("the migration created the schema")
	}
}

func TestAFailingFileLeavesNothingHalfApplied(t *testing.T) {
	pool := scratchPool(t)
	ctx := context.Background()
	mustExec(t, pool, "create schema feature")
	set := MigrationSet{Schema: "feature", Files: fstest.MapFS{
		"0002_good.sql": {Data: []byte("create table feature.good (id int)")},
		"0003_bad.sql":  {Data: []byte("create table feature.bad (id nosuchtype)")},
	}}
	err := Migrate(ctx, pool, set)
	if err == nil || !strings.Contains(err.Error(), "0003_bad") {
		t.Fatalf("want the failing file named, got %v", err)
	}
	var good bool
	if err := pool.QueryRow(ctx, "select to_regclass('feature.good') is not null").Scan(&good); err != nil {
		t.Fatal(err)
	}
	if good {
		t.Error("the file before the failing one stayed applied")
	}
}

func TestMigrateReportsASetThatCannotBeRead(t *testing.T) {
	// The files are read before the pool is touched, so no database is needed.
	set := MigrationSet{Schema: "feature", Files: unreadableFS{}}
	if err := Migrate(context.Background(), nil, set); err == nil || !strings.Contains(err.Error(), "read migrations for feature") {
		t.Errorf("want a read error naming the schema, got %v", err)
	}
}

func TestMigrateReportsAPoolThatCannotBeginATransaction(t *testing.T) {
	pool := scratchPool(t)
	pool.Close()
	err := Migrate(context.Background(), pool, oneFileSet("feature", "select 1"))
	if err == nil || !strings.Contains(err.Error(), "begin") {
		t.Errorf("want a begin error, got %v", err)
	}
}

func TestMigrateReportsALedgerItCannotRead(t *testing.T) {
	cases := []struct {
		name  string
		setup string
	}{
		{"a version that is not a number", "create table feature.schema_migrations (version text, name text); insert into feature.schema_migrations values ('x', 'y')"},
		{"a ledger with no version column", "create table feature.schema_migrations (name text)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := scratchPool(t)
			mustExec(t, pool, "create schema feature")
			mustExec(t, pool, tc.setup)
			err := Migrate(context.Background(), pool, oneFileSet("feature", "select 1"))
			if err == nil || !strings.Contains(err.Error(), "read ledger") {
				t.Errorf("want a ledger read error, got %v", err)
			}
		})
	}
}

func TestMigrateReportsAFileItCannotRecord(t *testing.T) {
	pool := scratchPool(t)
	mustExec(t, pool, "create schema feature")
	mustExec(t, pool, `create table feature.schema_migrations (
		version int primary key, name text not null, applied_at timestamptz not null default now(), extra text not null)`)
	err := Migrate(context.Background(), pool, oneFileSet("feature", "select 1"))
	if err == nil || !strings.Contains(err.Error(), "record feature migration 0002") {
		t.Errorf("want a record error, got %v", err)
	}
}

func TestLoadReportsAFileThatCannotBeRead(t *testing.T) {
	set := MigrationSet{Schema: "feature", Files: brokenFileFS{}}
	if _, err := set.Load(); err == nil || !strings.Contains(err.Error(), "read 0002_things.sql") {
		t.Errorf("want a read error naming the file, got %v", err)
	}
}

var errUnreadable = errors.New("unreadable")

// unreadableFS fails to list its directory.
type unreadableFS struct{}

func (unreadableFS) Open(string) (fs.File, error) { return nil, errUnreadable }

// brokenFileFS lists a migration whose content cannot be read.
type brokenFileFS struct{}

func (brokenFileFS) Open(name string) (fs.File, error) {
	if name == "." {
		return fstest.MapFS{"0002_things.sql": {}}.Open(".")
	}
	return nil, errUnreadable
}

// A constraint that is checked at commit time lets every statement succeed and fails the commit, so
// the whole run is rolled back and the error names the commit.
func TestMigrateReportsAConstraintThatFailsAtCommit(t *testing.T) {
	pool := scratchPool(t)
	ctx := context.Background()
	mustExec(t, pool, "create schema feature")
	body := `create table feature.parent (id int primary key);
create table feature.child (parent_id int references feature.parent (id) deferrable initially deferred);
insert into feature.child values (1)`
	err := Migrate(ctx, pool, oneFileSet("feature", body))
	if err == nil || !strings.Contains(err.Error(), "commit feature") {
		t.Fatalf("want a commit error naming the schema, got %v", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, "select to_regclass('feature.child') is not null").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("a failed commit left the table behind")
	}
}

// A role that may use the schema but not create in it cannot make the ledger.
func TestMigrateReportsALedgerItCannotCreate(t *testing.T) {
	pool := scratchPool(t)
	ctx := context.Background()
	role := fmt.Sprintf("st_serverdb_role_%d", time.Now().UnixNano())
	const password = "scratch-role-password" // #nosec G101 -- test-only role
	mustExec(t, pool, "create schema feature")
	mustExec(t, pool, fmt.Sprintf("create role %s login password '%s'", role, password))
	t.Cleanup(func() {
		mustExec(t, pool, "drop owned by "+role)
		mustExec(t, pool, "drop role "+role)
	})
	mustExec(t, pool, fmt.Sprintf("grant usage on schema feature to %s", role))

	cfg := pool.Config().Copy()
	cfg.ConnConfig.User = role
	cfg.ConnConfig.Password = password
	limited, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(limited.Close)

	err = Migrate(ctx, limited, oneFileSet("feature", "select 1"))
	if err == nil || !strings.Contains(err.Error(), "create ledger in feature") {
		t.Errorf("want a create-ledger error naming the schema, got %v", err)
	}
}
