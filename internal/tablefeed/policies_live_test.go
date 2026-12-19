package tablefeed

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The catalogue queries are checked against a real Postgres: what pg_depend records for a policy is not
// something a fake can be trusted to agree with. Skipped unless SUPATYPE_TEST_ROWCACHE_DSN names a
// throwaway database.
func livePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_ROWCACHE_DSN")
	if dsn == "" {
		t.Skip("SUPATYPE_TEST_ROWCACHE_DSN is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestRealPolicyDependenciesAreReadFromTheCatalogue(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	n := time.Now().UnixNano() % 1_000_000_000
	name := func(s string) string { return fmt.Sprintf("tf_%s_%d", s, n) }
	plain, flag, gated, chained, claims, vetted, unvetted, viewed, vw := name("plain"), name("flag"), name("gated"),
		name("chained"), name("claims"), name("vetted"), name("unvetted"), name("viewed"), name("vw")
	fn := name("fn")

	stmts := []string{
		"create table " + plain + " (id int primary key)",
		"create table " + flag + " (id int primary key, on_ boolean)",
		"create table " + gated + " (id int primary key)",
		"create table " + chained + " (id int primary key)",
		"create table " + claims + " (id int primary key, owner uuid)",
		"create table " + vetted + " (id int primary key)",
		"create table " + unvetted + " (id int primary key)",
		"create table " + viewed + " (id int primary key)",
		"create view " + vw + " as select * from " + flag,
		"create function public." + fn + "() returns boolean language sql stable as $$ select true $$",
		// A policy that reads another table.
		"create policy p on " + gated + " using (exists (select 1 from " + flag + " where on_))",
		// A policy that reads a table which has a policy of its own that reads a third.
		"create policy p on " + chained + " using (exists (select 1 from " + gated + "))",
		// Claim-only helpers and catalogue functions read no table.
		"create policy p on " + claims + " using (owner = auth.uid() and auth.role() = 'authenticated' and now() > '2000-01-01')",
		"create policy p on " + vetted + " using (coalesce(auth.claim_text('plan'), '') <> '')",
		// A function nobody vetted could read anything.
		"create policy p on " + unvetted + " using (public." + fn + "())",
		// A view hides what it reads.
		"create policy p on " + viewed + " using (exists (select 1 from " + vw + "))",
	}
	t.Cleanup(func() {
		for _, s := range []string{"drop view if exists " + vw, "drop function if exists public." + fn + "()"} {
			_, _ = pool.Exec(ctx, s)
		}
		for _, tbl := range []string{plain, flag, gated, chained, claims, vetted, unvetted, viewed} {
			_, _ = pool.Exec(ctx, "drop table if exists "+tbl+" cascade")
		}
	})
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if strings.HasPrefix(s, "create table") {
			tbl := strings.Fields(s)[2]
			if _, err := pool.Exec(ctx, "alter table "+tbl+" enable row level security"); err != nil {
				t.Fatal(err)
			}
		}
	}

	var p Policies
	if err := p.Refresh(ctx, pool); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	reads := func(table string) (string, bool) {
		keys, everything, ok := p.Resolve([]string{Key("public", table)})
		if !ok {
			t.Fatalf("%s is not a known base table", table)
		}
		return strings.Join(keys, ","), everything
	}
	k := func(tables ...string) string {
		var out []string
		for _, tbl := range tables {
			out = append(out, Key("public", tbl))
		}
		return strings.Join(sortedStrings(out), ",")
	}

	for _, c := range []struct {
		name, table, wantReads string
		wantEverything         bool
	}{
		{"a table with no policy reads only itself", plain, k(plain), false},
		{"a policy that reads another table", gated, k(gated, flag), false},
		{"a policy through a policy", chained, k(chained, gated, flag), false},
		{"claim helpers and catalogue functions read nothing", claims, k(claims), false},
		{"a claim helper with an argument", vetted, k(vetted), false},
		{"an unvetted function depends on everything", unvetted, "", true},
		{"a view depends on everything", viewed, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, everything := reads(c.table)
			if everything != c.wantEverything {
				t.Errorf("everything = %v, want %v", everything, c.wantEverything)
			}
			if !c.wantEverything && got != c.wantReads {
				t.Errorf("reads %q, want %q", got, c.wantReads)
			}
		})
	}
	if _, _, ok := p.Resolve([]string{Key("public", vw)}); ok {
		t.Error("a view was treated as a base table")
	}
	if _, _, ok := p.Resolve([]string{Key("public", "no_such_table_"+fmt.Sprint(n))}); ok {
		t.Error("a table that does not exist was treated as known")
	}
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// The worker names a written partition and its partitioned ancestors, but not the parent of a plain
// inheritance child, so a read of an inheritance parent cannot be cleared by a write to a child.
func TestInheritanceParentsAreNotKnownButPartitionedParentsAre(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	n := time.Now().UnixNano() % 1_000_000_000
	parent, child := fmt.Sprintf("tf_ihp_%d", n), fmt.Sprintf("tf_ihc_%d", n)
	pparent, pleaf := fmt.Sprintf("tf_pp_%d", n), fmt.Sprintf("tf_pl_%d", n)
	t.Cleanup(func() {
		for _, tbl := range []string{child, parent, pleaf, pparent} {
			_, _ = pool.Exec(ctx, "drop table if exists "+tbl+" cascade")
		}
	})
	for _, s := range []string{
		"create table " + parent + " (id int)",
		"create table " + child + " () inherits (" + parent + ")",
		"create table " + pparent + " (id int) partition by range (id)",
		"create table " + pleaf + " partition of " + pparent + " for values from (0) to (100)",
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var p Policies
	if err := p.Refresh(ctx, pool); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	known := func(tbl string) bool { _, _, ok := p.Resolve([]string{Key("public", tbl)}); return ok }
	if known(parent) {
		t.Error("an inheritance parent was treated as known: a write to its child is never named by the feed")
	}
	for _, tbl := range []string{child, pparent, pleaf} {
		if !known(tbl) {
			t.Errorf("%s should be known", tbl)
		}
	}
}

// A policy added by hand is noticed by the fingerprint, without reading the whole catalogue again.
func TestACatalogueChangeMadeByHandChangesTheFingerprint(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	n := time.Now().UnixNano() % 1_000_000_000
	a, b := fmt.Sprintf("tf_fa_%d", n), fmt.Sprintf("tf_fb_%d", n)
	t.Cleanup(func() {
		for _, tbl := range []string{a, b} {
			_, _ = pool.Exec(ctx, "drop table if exists "+tbl+" cascade")
		}
	})
	for _, s := range []string{
		"create table " + a + " (id int primary key)",
		"create table " + b + " (id int primary key)",
		"alter table " + a + " enable row level security",
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var p Policies
	if err := p.Refresh(ctx, pool); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if changed, err := p.Changed(ctx, pool); err != nil || changed {
		t.Fatalf("Changed on an untouched catalogue = %v, %v; want false", changed, err)
	}
	for _, s := range []string{
		"create policy p on " + a + " using (exists (select 1 from " + b + "))",
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if changed, err := p.Changed(ctx, pool); err != nil || !changed {
		t.Errorf("Changed after a hand-made policy = %v, %v; want true", changed, err)
	}
	if err := p.Refresh(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "alter table "+b+" add column extra int"); err != nil {
		t.Fatal(err)
	}
	if changed, _ := p.Changed(ctx, pool); !changed {
		t.Error("a new column was not noticed")
	}
}
