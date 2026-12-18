package rowcachelife

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/rowcache"
)

// ─── a database that answers the three questions a reconcile asks ────────────

type rows struct {
	data [][]any
	i    int
}

func (r *rows) Next() bool { r.i++; return r.i <= len(r.data) }
func (r *rows) Scan(dest ...any) error {
	for i, v := range r.data[r.i-1] {
		switch d := dest[i].(type) {
		case *string:
			*d = v.(string)
		case *bool:
			*d = v.(bool)
		default:
			return fmt.Errorf("unsupported destination %T", dest[i])
		}
	}
	return nil
}
func (r *rows) Close()                                       {}
func (r *rows) Err() error                                   { return nil }
func (r *rows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *rows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *rows) Values() ([]any, error)                       { return nil, nil }
func (r *rows) RawValues() [][]byte                          { return nil }
func (r *rows) Conn() *pgx.Conn                              { return nil }

// database keeps a catalogue of registrations, and the set each reconcile asked for.
type database struct {
	mu         sync.Mutex
	registered map[string]bool
	asked      [][]string
	schemas    []string
}

func newDatabase() *database { return &database{registered: map[string]bool{}} }

func (d *database) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case strings.Contains(sql, "unnest"):
		tables := append([]string(nil), args[1].([]string)...)
		schema := args[0].(string)
		d.asked = append(d.asked, tables)
		d.schemas = append(d.schemas, schema)
		var out [][]any
		for _, t := range tables {
			out = append(out, []any{t, schema + "." + t, true})
		}
		return &rows{data: out}, nil
	case strings.Contains(sql, "rowcache_reg r"):
		var out [][]any
		for q := range d.registered {
			out = append(out, []any{q})
		}
		return &rows{data: out}, nil
	case strings.Contains(sql, "rowcache_unregister"):
		delete(d.registered, args[0].(string))
		return &rows{data: [][]any{{true}}}, nil
	case strings.Contains(sql, "rowcache_register"):
		d.registered[args[0].(string)] = true
		return &rows{data: [][]any{{true}}}, nil
	}
	return nil, fmt.Errorf("unexpected statement %q", sql)
}

func (d *database) registeredTables() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for q := range d.registered {
		out = append(out, strings.TrimPrefix(q, "public."))
	}
	sort.Strings(out)
	return out
}

func (d *database) lastSchema() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.schemas) == 0 {
		return ""
	}
	return d.schemas[len(d.schemas)-1]
}

func (d *database) lastAsked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.asked) == 0 {
		return nil
	}
	return d.asked[len(d.asked)-1]
}

// ─── a manifest holder that behaves like the gateway's ───────────────────────

type holder struct {
	mu       sync.Mutex
	m        *proxy.RouteManifest
	hooks    []func()
	notReady bool
}

func (h *holder) Ready() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.notReady
}

func (h *holder) OnInstalled(fn func()) { h.mu.Lock(); h.hooks = append(h.hooks, fn); h.mu.Unlock() }
func (h *holder) Served() *proxy.RouteManifest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.m
}

// Install is Reapply: the manifest goes live and every hook is told.
func (h *holder) Install(m *proxy.RouteManifest) {
	h.mu.Lock()
	h.m = m
	hooks := append([]func(){}, h.hooks...)
	h.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func (h *holder) ReloadFile(path string) error {
	m, err := proxy.Load(path)
	if err != nil {
		return err
	}
	h.Install(m)
	return nil
}

func rowsTrue() *bool { t := true; return &t }

func declaring(rowsOn ...string) *proxy.RouteManifest {
	m := &proxy.RouteManifest{Schema: "public", Cache: map[string]proxy.TableCache{}}
	for _, t := range rowsOn {
		m.Cache[t] = proxy.TableCache{Enabled: rowsTrue(), Rows: rowsTrue()}
	}
	return m
}

func lifecycleFor(h *holder, db *database, path string) *Lifecycle {
	return New(Config{
		Manifests:    h,
		ManifestPath: path,
		DB:           func() rowcache.DB { return db },
		Schema:       func() string { return "public" },
		Every:        time.Hour,
		Retry:        rowcache.Backoff{First: time.Millisecond, Max: 5 * time.Millisecond, Attempts: 5},
	}, false, true)
}

func start(t *testing.T, lc *Lifecycle) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	lc.Start(ctx, &wg)
	t.Cleanup(func() { cancel(); wg.Wait() })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ─── V1 ──────────────────────────────────────────────────────────────────────

// The manifest the server booted with is reconciled with nobody asking.
func TestTheBootManifestIsReconciledOnStart(t *testing.T) {
	db := newDatabase()
	h := &holder{m: declaring("company", "job_post")}
	start(t, lifecycleFor(h, db, ""))
	eventually(t, "the boot manifest's tables to be registered", func() bool {
		return strings.Join(db.registeredTables(), ",") == "company,job_post"
	})
}

// A manifest going live is reconciled, and only the tables declared `rows: true` are asked for.
func TestAManifestGoingLiveIsReconciledWithItsRowsTrueSet(t *testing.T) {
	db := newDatabase()
	h := &holder{m: declaring()}
	start(t, lifecycleFor(h, db, ""))
	m := declaring("company")
	m.Cache["page"] = proxy.TableCache{Enabled: rowsTrue()}
	h.Install(m)

	eventually(t, "company to be registered", func() bool { return strings.Join(db.registeredTables(), ",") == "company" })
	if got := strings.Join(db.lastAsked(), ","); got != "company" {
		t.Errorf("the reconcile asked for %q, want only the rows: true table, company", got)
	}
}

// The shared multi-tenant gateway has no tenant database, so there is nothing to reconcile.
func TestThePerTenantGatewayDoesNotReconcile(t *testing.T) {
	cfg := Config{Manifests: &holder{m: declaring("company")}, DB: func() rowcache.DB { return newDatabase() }}
	if lc := New(cfg, true, true); lc != nil {
		t.Error("a per-tenant gateway got a lifecycle")
	}
	if lc := New(cfg, false, false); lc != nil {
		t.Error("a server with no database got a lifecycle")
	}
}

// The explicit reconcile reads the file again: after a push the copy in memory is older than the file.
func TestTheExplicitReconcileReadsTheManifestFromDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"schema":"public","cache":{"company":{"enabled":true,"rows":true}}}`)
	first, err := proxy.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	db := newDatabase()
	h := &holder{m: first}
	lc := lifecycleFor(h, db, path)
	start(t, lc)
	eventually(t, "company to be registered at boot", func() bool { return strings.Join(db.registeredTables(), ",") == "company" })

	// A push rewrites the file; the watcher never fires, so memory still says company.
	write(`{"schema":"public","cache":{"job_post":{"enabled":true,"rows":true}}}`)
	if got := h.Served().Cache; len(got) != 1 || got["company"].Rows == nil {
		t.Fatalf("the test set-up is wrong: memory already moved: %+v", got)
	}

	out, err := lc.ReconcileNow(context.Background())
	if err != nil {
		t.Fatalf("ReconcileNow: %v", err)
	}
	if strings.Join(out.Registered, ",") != "job_post" || strings.Join(out.Unregistered, ",") != "company" {
		t.Errorf("outcome = %+v, want job_post registered and company unregistered", out)
	}
	if got := strings.Join(db.registeredTables(), ","); got != "job_post" {
		t.Errorf("registrations = %q, want job_post", got)
	}
}

func TestTheExplicitReconcileReportsAManifestItCannotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	lc := lifecycleFor(&holder{m: declaring()}, newDatabase(), path)
	if _, err := lc.ReconcileNow(context.Background()); err == nil {
		t.Error("an unreadable manifest was reported as success")
	}
}

// The REST path serves the schema the stored configuration overrides to, else the manifest's. Registering
// in another schema registers tables nobody reads.
func TestTablesAreRegisteredInTheSchemaTheRESTPathServes(t *testing.T) {
	for _, c := range []struct {
		name, manifest, stored, want string
	}{
		{"the manifest's schema when nothing overrides it", "app", "public", "app"},
		{"the stored override when it is not the default", "app", "custom", "custom"},
		{"public when neither says", "", "", "public"},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := newDatabase()
			m := declaring("company")
			m.Schema = c.manifest
			h := &holder{m: m}
			lc := New(Config{
				Manifests: h, DB: func() rowcache.DB { return db },
				Schema: func() string { return c.stored }, Every: time.Hour,
			}, false, true)
			start(t, lc)
			eventually(t, "a pass", func() bool { return db.lastSchema() != "" })
			if got := db.lastSchema(); got != c.want {
				t.Errorf("registered in schema %q, want %q", got, c.want)
			}
		})
	}
}

// A managed gateway whose keyspace is down at boot holds only the file manifest, which may declare
// nothing. Reconciling against it would unregister every table.
func TestNothingIsReconciledBeforeTheMergedManifestHasInstalled(t *testing.T) {
	db := newDatabase()
	db.registered["public.company"] = true
	h := &holder{m: declaring(), notReady: true}
	start(t, lifecycleFor(h, db, ""))

	time.Sleep(150 * time.Millisecond)
	if got := strings.Join(db.registeredTables(), ","); got != "company" {
		t.Fatalf("registrations = %q: a pass ran against the unmerged manifest and unregistered them", got)
	}

	h.mu.Lock()
	h.notReady = false
	h.mu.Unlock()
	h.Install(declaring("job_post"))
	eventually(t, "the merged manifest to be reconciled", func() bool {
		return strings.Join(db.registeredTables(), ",") == "job_post"
	})
}
