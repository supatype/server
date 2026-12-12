package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
)

func TestTheAfterHookListenerRunsOnlyForASingleProjectWithADatabase(t *testing.T) {
	manifest := func() *proxy.RouteManifest { return nil }
	withDSN := &config.Config{SQLDatabaseURL: "postgres://x/y"}

	if newAfterHookListener(&config.Config{}, manifest, false, false) != nil {
		t.Fatal("no DSN, nothing to read")
	}
	if newAfterHookListener(withDSN, manifest, false, true) != nil {
		t.Fatal("one listener cannot follow every tenant's database")
	}
	l := newAfterHookListener(withDSN, manifest, false, false)
	if l == nil {
		t.Fatal("a single project with a database should get a listener")
	}
	if st := l.Status(); st.Path != changelog.PathUnknown || st.Slot != changelog.SlotName {
		t.Fatalf("a listener that has not run reports unknown on its own slot, got %+v", st)
	}
}

// Cloud gives the listener its own replication login, so the listener must start from that DSN
// even where no SQL DSN is set.
func TestTheAfterHookListenerRunsOnItsOwnChangeLogDSN(t *testing.T) {
	manifest := func() *proxy.RouteManifest { return nil }
	if newAfterHookListener(&config.Config{ChangeLogDatabaseURL: "postgres://repl/y"}, manifest, false, false) == nil {
		t.Fatal("a change-log DSN alone is a database the listener can read")
	}
}

func TestTheRequestPathKeepsAfterHooksWithoutAListener(t *testing.T) {
	d := &Deps{Config: &config.Config{}}
	if newAfterRows(d).ChangeLogActive() {
		t.Fatal("no listener means the request path still fires after hooks")
	}
}

func TestAnEmptyManifestIsNeverNil(t *testing.T) {
	m := orEmptyManifest(func() *proxy.RouteManifest { return nil })()
	if m == nil || m.Schema != "public" {
		t.Fatalf("got %+v", m)
	}
}

// The manifest the bootstrap holds is handed to the listener as it is. This was reached only by the
// listener's own goroutine reading it before shutdown, which a test cannot make happen.
func TestAHeldManifestIsHandedToTheListenerUnchanged(t *testing.T) {
	held := &proxy.RouteManifest{Schema: "app"}
	if got := orEmptyManifest(func() *proxy.RouteManifest { return held })(); got != held {
		t.Fatalf("got %p, want the held manifest %p", got, held)
	}
}

func TestTheRequestPathSignsMarksWithTheSecretTheListenerChecks(t *testing.T) {
	d := &Deps{Config: &config.Config{JWTSecret: "shared"}}
	token := newAfterRows(d).Marks.Mint("posts")
	if table, ok := modelhooks.NewRequestPathMarks("shared").Verify(token); !ok || table != "posts" {
		t.Fatal("a mark minted by the middleware must verify with the JWT secret the listener uses")
	}
}

// The listener reads everything per batch from the manifest the bootstrap holds, and sends hooks
// to the same worker the request path does.
func TestTheListenerConfigReadsTheLiveManifest(t *testing.T) {
	cfg := &config.Config{FunctionsWorkerURL: "http://worker:8001", JWTSecret: "s"}
	m := &proxy.RouteManifest{
		Schema: "app",
		Hooks:  map[string]proxy.TableHooks{"posts": {"afterChange": {Function: "index-post"}}},
		Tables: map[string]proxy.TableMeta{"posts": {PrimaryKey: []string{"id"}}},
	}
	lc := listenerConfig(cfg, "postgres://x/y", func() *proxy.RouteManifest { return m }, false)
	if lc.Schema() != "app" || lc.Hooks()["posts"]["afterChange"].Function != "index-post" {
		t.Fatalf("schema %q hooks %+v", lc.Schema(), lc.Hooks())
	}
	if shape, ok := lc.Shapes()("posts"); !ok || shape.PrimaryKey[0] != "id" {
		t.Fatalf("shape %+v %v", shape, ok)
	}
	url, err := lc.Resolve("index-post")
	if err != nil || url != "http://worker:8001/"+modelhooks.HooksRoutePrefix+"index-post" {
		t.Fatalf("hook URL = %q, %v", url, err)
	}
}

// The request path reads written rows back from the tenant's own PostgREST, as the service role.
func TestTheRequestPathReadsBackFromTheManifestsPostgREST(t *testing.T) {
	var auth string
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer rest.Close()
	d := &Deps{
		Config:      &config.Config{ServiceRoleKey: "service"},
		ManifestFor: func(*http.Request) *proxy.RouteManifest { return &proxy.RouteManifest{PostgRESTURL: rest.URL} },
		APIStore:    apiconfig.NewFileStore(filepath.Join(t.TempDir(), "api-config.json")),
	}
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/posts", nil)
	rows, err := newAfterRows(d).Reader.ByKeys(context.Background(), req, "posts", []string{"id"}, []map[string]string{{"id": "1"}})
	if err != nil || len(rows) != 1 || auth != "Bearer service" {
		t.Fatalf("rows %v err %v auth %q", rows, err, auth)
	}
}

// Dead letters are kept only where there is a SQL login to keep them over, and a pool that cannot
// open leaves deliveries logged, as they were before dead letters existed.
func TestTheDeadLetterStoreOpensOnlyOnAUsableSQLLogin(t *testing.T) {
	if store, closeStore := newDeadLetterStore(&config.Config{}); store != nil || closeStore != nil {
		t.Fatal("no SQL DSN, no store")
	}
	if store, closeStore := openDeadLetterStore("postgres://u:p@host:notaport/db", deadLetterPoolConns); store != nil || closeStore != nil {
		t.Fatal("a connection string that does not parse must leave no store")
	}
	if store, closeStore := openDeadLetterStore("postgres://u:p@127.0.0.1:1/db", 0); store != nil || closeStore != nil {
		t.Fatal("a pool that cannot hold a connection must leave no store")
	}
	store, closeStore := openDeadLetterStore("postgres://u:p@127.0.0.1:1/db", deadLetterPoolConns)
	if store == nil || closeStore == nil {
		t.Fatal("a valid DSN opens a store without connecting, since the pool is lazy")
	}
	closeStore()
}

// idleLetters is a dead-letter store holding one letter, enough to answer a listing.
type idleLetters struct{}

func (idleLetters) Save(context.Context, changelog.DeadLetter) error { return nil }

func (idleLetters) List(context.Context, changelog.ListFilter) ([]changelog.DeadLetter, error) {
	return []changelog.DeadLetter{{ID: 1, Function: "fn"}}, nil
}

func (idleLetters) Select(context.Context, changelog.Selector, int) ([]changelog.DeadLetter, error) {
	return nil, nil
}

func (idleLetters) Payload(context.Context, int64) (json.RawMessage, error) { return nil, nil }

func (idleLetters) RecordFailure(context.Context, int64, string) error { return nil }

func (idleLetters) Delete(context.Context, changelog.Selector) (int64, error) { return 0, nil }

// The admin API reaches the dead letters through the listener, which is supplied by option after the
// handler is built, and answers 503 where there is no listener.
func TestTheAdminAPIServesDeadLettersFromTheListener(t *testing.T) {
	without := newRig(t, "dev")
	if rec := without.do(http.MethodGet, "/admin/v1/hooks/dead-letters", asServiceRole); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no listener: %d %s, want 503", rec.Code, rec.Body)
	}
	listener := changelog.New(changelog.Config{DeadLetters: idleLetters{}})
	with := newRigWith(t, "dev", nil, []DepsOption{WithAfterHookListener(listener)})
	rec := with.do(http.MethodGet, "/admin/v1/hooks/dead-letters", asServiceRole)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"function":"fn"`) {
		t.Fatalf("with a listener: %d %s, want the stored letter", rec.Code, rec.Body)
	}
}
