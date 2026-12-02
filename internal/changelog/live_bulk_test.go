package changelog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/txwrite"
)

// T9: the transaction path's writes are seen by the change-log listener as a REST write is, carrying the
// caller and the hook depth through the actor marker its pre-request call writes. When the request path
// fires the after hook itself, the mark it puts in request.headers makes the listener skip it, so the
// hook is called once.
//
// Needs the logical Postgres of the other live tests (SUPATYPE_TEST_LOGICAL_DSN, a superuser) and the
// data login of the same server in SUPATYPE_LIVE_TXWRITE_DATA_DSN (supatype_mcp_data).

const bulkCaller = "00000000-0000-0000-0000-00000000000c"

type bulkLive struct {
	cfg  Config
	exec *txwrite.Executor
	w    *stubWorker
}

func newBulkLive(t *testing.T, requestPathFires bool) *bulkLive {
	t.Helper()
	dataDSN := os.Getenv("SUPATYPE_LIVE_TXWRITE_DATA_DSN")
	if dataDSN == "" {
		t.Skip("set SUPATYPE_LIVE_TXWRITE_DATA_DSN to the data login of the logical Postgres")
	}
	dsn := liveDSN(t)
	installActorFunction(t, dsn)
	slot := "supatype_hooks_bulk_" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_"))
	exec(t, dsn,
		`CREATE SCHEMA IF NOT EXISTS auth`,
		`DROP TABLE IF EXISTS public.bulk_posts`,
		`CREATE TABLE public.bulk_posts (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), external_id text NOT NULL UNIQUE, title text)`,
		`ALTER TABLE public.bulk_posts REPLICA IDENTITY FULL`,
		`GRANT SELECT, INSERT, UPDATE ON public.bulk_posts TO authenticated`,
		`GRANT USAGE ON SCHEMA auth TO authenticated`,
		`SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '`+slot+`'`)
	t.Cleanup(func() {
		exec(t, dsn, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '`+slot+`' AND NOT active`)
	})

	w := newStubWorker(t)
	hooks := map[string]modelhooks.TableHooksView{"bulk_posts": {modelhooks.EventAfterChange: {Function: "on-change", TimeoutMs: 2000}}}
	shapes := modelhooks.ShapeFunc(func(table string) (modelhooks.TableShape, bool) {
		return modelhooks.TableShape{PrimaryKey: []string{"id"}}, table == "bulk_posts"
	})
	marks := modelhooks.NewRequestPathMarks("server-secret")
	cfg := Config{
		DSN:            dsn,
		Hooks:          func() map[string]modelhooks.TableHooksView { return hooks },
		Shapes:         func() modelhooks.ShapeFunc { return shapes },
		Resolve:        func(fn string) (string, error) { return w.srv.URL + "/" + fn, nil },
		Dispatcher:     modelhooks.NewDispatcher(nil, "test-secret"),
		FiredOnRequest: marks.Verify,
		Poll:           100 * time.Millisecond,
		Slot:           slot,
	}
	after := &modelhooks.AfterRows{
		// The change log owns every table it has a shape for, unless this test says the request path does.
		ChangeLogActive: func() bool { return !requestPathFires },
		Shapes:          func(*http.Request) modelhooks.ShapeFunc { return shapes },
		Marks:           marks,
	}
	runner := modelhooks.NewRunner(modelhooks.Options{
		Dispatcher: modelhooks.NewDispatcher(nil, "test-secret"),
		Hooks:      func(*http.Request) map[string]modelhooks.TableHooksView { return hooks },
		ResolveURL: func(_ *http.Request, fn string) (string, error) { return w.srv.URL + "/" + fn, nil },
		Claims: func(*http.Request) *modelhooks.Claims {
			return &modelhooks.Claims{Sub: bulkCaller, Role: "authenticated"}
		},
		RequestID: func(*http.Request) string { return "req-bulk" },
		AfterRows: after,
	})
	pool, err := txwrite.OpenPool(context.Background(), dataDSN, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &bulkLive{cfg: cfg, exec: txwrite.New(txwrite.Config{Pool: pool}, txwrite.WithHooks(runner, after)), w: w}
}

func (b *bulkLive) upsert(t *testing.T, depth int, titlePrefix string, from, to int) {
	t.Helper()
	recs := make([]map[string]json.RawMessage, 0, to-from)
	for i := from; i < to; i++ {
		recs = append(recs, map[string]json.RawMessage{
			"external_id": json.RawMessage(fmt.Sprintf(`"k%d"`, i)), "title": json.RawMessage(fmt.Sprintf(`"%s%d"`, titlePrefix, i)),
		})
	}
	_, err := b.exec.Upsert(context.Background(), txwrite.UpsertCall{
		Identity: txwrite.Identity{
			Claims: map[string]any{"role": txwrite.AppRole, "sub": bulkCaller}, ClientID: "client-1", RequestID: "req-bulk",
			Depth: depth, Schema: "public",
		},
		Table:   txwrite.Table{Schema: "public", Name: "bulk_posts", Key: []string{"id"}, UpsertKey: "external_id", Returning: []string{"id", "external_id", "title"}},
		Records: recs,
	})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := b.exec.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func rowsDelivered(calls []received, op string) int {
	n := 0
	for _, c := range calls {
		if c.Body.Operation == op {
			n += len(c.Body.Rows)
		}
	}
	return n
}

func TestLiveT9TheListenerSeesABulkWriteAsTheCaller(t *testing.T) {
	b := newBulkLive(t, false)
	_, stop := start(t, b.cfg)
	defer stop()

	b.upsert(t, 0, "n", 0, 30)  // 30 inserts
	b.upsert(t, 0, "u", 10, 30) // 20 updates
	calls := b.w.waitFor(t, 2)

	if got := rowsDelivered(calls, "insert"); got != 30 {
		t.Errorf("inserted rows delivered = %d, want 30", got)
	}
	if got := rowsDelivered(calls, "update"); got != 20 {
		t.Errorf("updated rows delivered = %d, want 20", got)
	}
	for _, c := range calls {
		if c.Body.User == nil || c.Body.User.Sub != bulkCaller || c.Body.RequestID != "req-bulk" {
			t.Errorf("%s delivery: user %+v request %q, want the caller and the request id", c.Body.Operation, c.Body.User, c.Body.RequestID)
		}
		if c.Depth != "1" {
			t.Errorf("%s delivery depth = %q, want 1", c.Body.Operation, c.Depth)
		}
	}
}

func TestLiveT9TheListenerCarriesTheHookDepth(t *testing.T) {
	b := newBulkLive(t, false)
	_, stop := start(t, b.cfg)
	defer stop()
	b.upsert(t, 2, "n", 0, 3)
	calls := b.w.waitFor(t, 1)
	if len(calls) == 0 || calls[0].Depth != "3" {
		t.Fatalf("deliveries = %+v, want a depth one deeper than the write's 2", calls)
	}
}

func TestLiveT9WhenTheRequestPathFiresTheListenerSkipsTheWrite(t *testing.T) {
	b := newBulkLive(t, true)
	_, stop := start(t, b.cfg)
	defer stop()

	b.upsert(t, 0, "n", 0, 5)
	calls := b.w.waitFor(t, 1)
	if len(calls) != 1 {
		t.Fatalf("%d deliveries, want one: the request path fired and the listener must have skipped the write: %+v", len(calls), calls)
	}
	if calls[0].Body.Operation != "insert" || calls[0].Body.User == nil || calls[0].Body.User.Sub != bulkCaller {
		t.Errorf("the request-path call = %+v, want the insert, as the caller", calls[0].Body)
	}
}
