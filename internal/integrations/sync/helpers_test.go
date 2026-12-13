package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	gosync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

type pacingResponse = pacing.Response

var t0 = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

const testTenant = "account-1.example.test"

// stmt is one statement a fake transaction received.
type stmt struct {
	sql  string
	args []any
}

// fakeDB hands out fakeTx values that share one log of statements.
type fakeDB struct {
	mu       gosync.Mutex
	stmts    []stmt
	begun    int
	commits  int
	rollback int
	beginErr error
	commit   error
	roleErr  error
	// exec answers a statement with the rows it affected; nil answers 1.
	exec func(s stmt) (int64, error)
	// query answers a SELECT of one text column with its values; nil answers none.
	query func(s stmt) ([]string, error)
	// scanErr and rowsErr make the rows a query returns fail on Scan or at the end.
	scanErr, rowsErr error
}

func (d *fakeDB) Begin(context.Context) (pgx.Tx, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	d.begun++
	return &fakeTx{db: d}, nil
}

func (d *fakeDB) statements() []stmt {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]stmt{}, d.stmts...)
}

// writes are the statements after the role switch.
func (d *fakeDB) writes() []stmt {
	var out []stmt
	for _, s := range d.statements() {
		if s.sql != "SET LOCAL ROLE service_role" {
			out = append(out, s)
		}
	}
	return out
}

type fakeTx struct {
	pgx.Tx
	db *fakeDB
}

func (t *fakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.db.mu.Lock()
	s := stmt{sql: sql, args: args}
	t.db.stmts = append(t.db.stmts, s)
	exec, roleErr := t.db.exec, t.db.roleErr
	t.db.mu.Unlock()
	if sql == "SET LOCAL ROLE service_role" && roleErr != nil {
		return pgconn.CommandTag{}, roleErr
	}
	if exec == nil || sql == "SET LOCAL ROLE service_role" {
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
	n, err := exec(s)
	return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", n)), err
}

func (t *fakeTx) Commit(context.Context) error {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.commits++
	return t.db.commit
}

func (t *fakeTx) Rollback(context.Context) error {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.rollback++
	return nil
}

// fakeEvent is a stored event and how it ended.
type fakeEvent struct {
	ev     store.Event
	state  string
	next   time.Time
	reason string
}

// fakeStore is an events table. Claims move rows under one lock, as FOR UPDATE SKIP LOCKED does in
// the database: a row is handed to exactly one caller.
type fakeStore struct {
	mu        gosync.Mutex
	events    []*fakeEvent
	now       time.Time
	claimErr  error
	writeErr  error
	claims    int
	leader    bool
	purgeErr  error
	purged    [2]time.Time
	purgeSize int
}

func newFakeStore() *fakeStore { return &fakeStore{now: t0, leader: true} }

func (f *fakeStore) add(ev store.Event) *fakeEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	fe := &fakeEvent{ev: ev, state: store.EventPending, next: f.now}
	f.events = append(f.events, fe)
	return fe
}

func (f *fakeStore) ClaimEvents(_ context.Context, limit int, _ time.Duration) ([]store.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	var out []store.Event
	for _, fe := range f.events {
		if len(out) == limit {
			break
		}
		due := (fe.state == store.EventPending || fe.state == store.EventFailed) && !fe.next.After(f.now)
		if !due {
			continue
		}
		fe.state = store.EventProcessing
		fe.ev.Attempts++
		out = append(out, fe.ev)
	}
	return out, nil
}

func (f *fakeStore) find(id int64) *fakeEvent {
	for _, fe := range f.events {
		if fe.ev.ID == id {
			return fe
		}
	}
	return nil
}

func (f *fakeStore) settle(id int64, state string, next time.Time, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	fe := f.find(id)
	fe.state, fe.next, fe.reason = state, next, reason
	return nil
}

func (f *fakeStore) CompleteEvent(_ context.Context, id int64) error {
	return f.settle(id, store.EventDone, time.Time{}, "")
}

func (f *fakeStore) RetryEvent(_ context.Context, id int64, next time.Time, reason string) error {
	return f.settle(id, store.EventFailed, next, reason)
}

func (f *fakeStore) KillEvent(_ context.Context, id int64, reason string) error {
	return f.settle(id, store.EventDead, time.Time{}, reason)
}

func (f *fakeStore) PurgeEvents(_ context.Context, done, dead time.Time, batch int) (int64, error) {
	f.purged = [2]time.Time{done, dead}
	f.purgeSize = batch
	return 3, f.purgeErr
}

func (f *fakeStore) WithLeader(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if !f.leader {
		return false, nil
	}
	return true, fn(ctx)
}

func (f *fakeStore) get(id int64) fakeEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.find(id)
}

// fakeCaller answers a refetch.
type fakeCaller struct {
	mu    gosync.Mutex
	calls []callRecord
	reply func(c callRecord) (*pacing.Response, error)
}

type callRecord struct {
	integration, tenant string
	req                 spec.RequestSpec
	vars                map[string]string
}

func (f *fakeCaller) Do(_ context.Context, integration, tenant string, req spec.RequestSpec, vars map[string]string) (*pacing.Response, error) {
	c := callRecord{integration, tenant, req, vars}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	return f.reply(c)
}

func jsonReply(status int, body string) func(callRecord) (*pacing.Response, error) {
	return func(callRecord) (*pacing.Response, error) {
		return &pacing.Response{Status: status, Header: http.Header{}, Body: []byte(body)}, nil
	}
}

type erasureCall struct {
	integration string
	rule        spec.ErasureRule
	tenant      string
	body        any
}

type fakeEraser struct {
	mu    gosync.Mutex
	calls []erasureCall
	err   error
}

func (f *fakeEraser) HandleTopic(_ context.Context, integration string, rule spec.ErasureRule, tenant string, body any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, erasureCall{integration, rule, tenant, body})
	return f.err
}

type hookCall struct {
	function string
	payload  map[string]any
}

type fakeHooks struct {
	calls []hookCall
	reply func(function string) (HookAnswer, error)
}

func (f *fakeHooks) Call(_ context.Context, function string, payload []byte) (HookAnswer, error) {
	var decoded map[string]any
	_ = json.Unmarshal(payload, &decoded)
	f.calls = append(f.calls, hookCall{function, decoded})
	if f.reply == nil {
		return HookAnswer{}, nil
	}
	return f.reply(function)
}

// orderSource is a model synced from the topics "orders/save" and "orders/remove".
func orderSource() spec.Source {
	return spec.Source{
		Model: "Order", Integration: "acme", ID: "id",
		Columns: spec.SourceColumns{ID: "external_id", Tenant: "account", Version: "updated"},
		Version: &spec.Version{Path: "updated_at"},
		Save:    []string{"orders/save"}, Remove: []string{"orders/remove"},
		Map:  map[string]string{"total": "total", "status": "status"},
		Keep: "raw",
		Children: []spec.Child{{
			Path: "items", Table: "order_items", ParentColumn: "order_id", ID: "id",
			Columns: spec.ChildColumns{ID: "external_id", Tenant: "account"},
			Map:     map[string]string{"sku": "sku"},
		}},
	}
}

// acmeSet is one integration with the order source and erasure topics.
func acmeSet(unsigned bool, src spec.Source) *spec.Set {
	return &spec.Set{
		Integrations: map[string]spec.Integration{"acme": {
			Name: "acme",
			Events: &spec.Events{
				Tenant:   &spec.Locator{Header: "X-Account", Unsigned: unsigned},
				Handlers: map[string]string{"orders/hooked": "on-order"},
			},
			Erasure: map[string]spec.ErasureRule{
				"people/erase":  {EraseSubject: "person.id"},
				"account/erase": {EraseTenant: true},
			},
		}},
		Sources: map[string]spec.Source{"orders": src},
	}
}

// rig is a processor over fakes.
type rig struct {
	p      *Processor
	store  *fakeStore
	db     *fakeDB
	caller *fakeCaller
	eraser *fakeEraser
	hooks  *fakeHooks
	logs   *logtest.Hook
}

func newRig(t *testing.T, set *spec.Set) *rig {
	t.Helper()
	r := &rig{store: newFakeStore(), db: &fakeDB{}, caller: &fakeCaller{}, eraser: &fakeEraser{}, hooks: &fakeHooks{}}
	logger, hook := logtest.NewNullLogger()
	r.logs = hook
	r.p = NewProcessor(Config{
		Store: r.store, DB: r.db, Set: func() *spec.Set { return set },
		Caller: r.caller, Eraser: r.eraser, Hooks: r.hooks, Schema: "workspace",
		Now: func() time.Time { return t0 }, Log: logrus.NewEntry(logger),
	})
	return r
}

var nextID int64

func newEvent(topic, body string) store.Event {
	nextID++
	return store.Event{
		ID: nextID, Integration: "acme", EventID: fmt.Sprintf("evt-%d", nextID),
		Topic: topic, Tenant: testTenant, Body: json.RawMessage(body),
	}
}

// run adds an event, runs one pass and returns how the event ended.
func (r *rig) run(t *testing.T, ev store.Event) fakeEvent {
	t.Helper()
	r.store.add(ev)
	if _, err := r.p.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	return r.store.get(ev.ID)
}
