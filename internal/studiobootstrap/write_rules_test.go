package studiobootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/supatype/server/internal/data"
)

const shopAST = `{"models":[
	{"name":"Price","annotations":{"db":{"tableName":"prices"},"platform":{"access":{
	  "read":{"type":"public"},"create":{"type":"role","roles":["service_role"]},
	  "update":{"type":"any","rules":[{"type":"role","roles":["admin"]},{"type":"owner","field":"seller"}]},
	  "delete":{"type":"private"}}}}},
	{"name":"Note","annotations":{"db":{"tableName":"notes"},"platform":{"access":{"create":{"type":"authenticated"}}}}},
	{"name":"bare","annotations":{}}
]}`

// shopStore is shopAST with its tables, each under row security and the policies a push gives it.
func shopStore(t *testing.T) (context.Context, *data.Resources, func(string)) {
	t.Helper()
	ctx, resources := snapshotStore(t, shopAST)
	pool, err := resources.AdminPool()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP TABLE IF EXISTS prices, notes`)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS prices, notes`) })
	exec(`CREATE TABLE prices (id int); ALTER TABLE prices ENABLE ROW LEVEL SECURITY;
	      CREATE POLICY prices_insert ON prices FOR INSERT WITH CHECK (false);
	      CREATE POLICY prices_studio_write ON prices FOR ALL USING (false);
	      CREATE TABLE notes (id int); ALTER TABLE notes ENABLE ROW LEVEL SECURITY`)
	writeRules.reset()
	t.Cleanup(writeRules.reset)
	return ctx, resources, exec
}

var stranger = Caller{AppRole: "anon"}

func TestWriteDeniedOnlyWhereNoRowCouldBeWritten(t *testing.T) {
	ctx, resources, _ := shopStore(t)
	user := Caller{UserID: "u1", AppRole: "authenticated"}
	admin := Caller{UserID: "u2", AppRole: "admin"}
	cases := []struct {
		name, table, op string
		caller          Caller
		want            bool
	}{
		{"a role the caller lacks", "prices", "create", stranger, true},
		{"the same for somebody signed in", "prices", "create", user, true},
		{"a rule about the row", "prices", "update", user, false},
		{"a role the caller has", "prices", "update", admin, false},
		{"a private operation", "prices", "delete", admin, true},
		{"signed in only, signed out", "notes", "create", stranger, true},
		{"signed in only, signed in", "notes", "create", user, false},
		{"a table with no rules", "bare", "create", stranger, false},
		{"a table the schema does not have", "elsewhere", "create", stranger, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WriteDenied(ctx, resources, tc.table, tc.op, tc.caller); got != tc.want {
				t.Errorf("denied = %v, want %v", got, tc.want)
			}
		})
	}
}

// Postgres admits a row any one policy admits, so a policy written by hand can allow what the schema's
// rule refuses.
func TestWriteDeniedLeavesATableOpenedByHandToTheDatabase(t *testing.T) {
	for name, sql := range map[string]string{
		"a policy of their own": `CREATE POLICY partners ON prices FOR INSERT WITH CHECK (true)`,
		"row security off":      `ALTER TABLE prices DISABLE ROW LEVEL SECURITY`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, resources, exec := shopStore(t)
			exec(sql)
			if WriteDenied(ctx, resources, "prices", "create", stranger) {
				t.Error("denied, want the database to decide")
			}
		})
	}
	t.Run("a policy that only reads or restricts", func(t *testing.T) {
		ctx, resources, exec := shopStore(t)
		exec(`CREATE POLICY seen ON prices FOR SELECT USING (true);
		      CREATE POLICY fewer ON prices AS RESTRICTIVE FOR INSERT WITH CHECK (true)`)
		if !WriteDenied(ctx, resources, "prices", "create", stranger) {
			t.Error("not denied, though neither policy admits a write")
		}
	})
}

// A push that opens a table must not leave its writers refused until the answer expires.
func TestARefusalIsNeverMadeOnOldRules(t *testing.T) {
	ctx, resources, exec := shopStore(t)
	if !WriteDenied(ctx, resources, "notes", "create", stranger) {
		t.Fatal("not denied before the push")
	}
	exec(`UPDATE _supatype.schema_state SET ast_snapshot = '{"models":[{"name":"notes","annotations":{"platform":{"access":{"create":{"type":"public"}}}}}]}'`)
	writeRules.mu.Lock()
	writeRules.loadedAt = time.Now().Add(-2 * writeRulesDenyAge)
	writeRules.mu.Unlock()
	if WriteDenied(ctx, resources, "notes", "create", stranger) {
		t.Error("still denied on the rules from before the push")
	}
}

func TestWriteDeniedIsFalseWhenTheRulesCannotBeRead(t *testing.T) {
	writeRules.reset()
	t.Cleanup(writeRules.reset)
	if WriteDenied(context.Background(), &data.Resources{}, "prices", "create", stranger) {
		t.Error("denied with no database to read the rules from")
	}
	if _, err := writeRulesOf(context.Background(), &data.Resources{}, []byte(`{"models":[]}`)); err == nil {
		t.Error("no error without a database")
	}
	if _, err := writeRulesOf(context.Background(), &data.Resources{}, []byte(`{`)); err == nil {
		t.Error("no error for a schema that is not JSON")
	}
}
