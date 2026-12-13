package sync

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	gosync "sync"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// fakeValues is the session values of some tenants. It counts how often each tenant was read.
type fakeValues struct {
	mu     gosync.Mutex
	byTen  map[string]map[string]any
	reads  map[string]int
	failOn error
}

func newFakeValues(tenant string, values map[string]any) *fakeValues {
	return &fakeValues{byTen: map[string]map[string]any{tenant: values}, reads: map[string]int{}}
}

func (f *fakeValues) SessionValues(_ context.Context, _, tenant string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[tenant]++
	if f.failOn != nil {
		return nil, f.failOn
	}
	return f.byTen[tenant], nil
}

func (f *fakeValues) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.reads {
		n += c
	}
	return n
}

// stampedOrders is the order model taking owner_account from the session value account_id, on the
// order and on its items.
func stampedOrders() spec.Source {
	src := orderSource()
	src.Columns.FromSession = map[string]string{"owner_account": "account_id"}
	src.Children[0].Columns.FromSession = map[string]string{"owner_account": "account_id"}
	return src
}

// insertedColumns reads the column names and values of an INSERT statement of the fake database.
func insertedColumns(t *testing.T, s stmt) map[string]any {
	t.Helper()
	open, closeAt := strings.Index(s.sql, "("), strings.Index(s.sql, ") VALUES")
	if !strings.HasPrefix(s.sql, "INSERT INTO") || open < 0 || closeAt < 0 {
		t.Fatalf("not an insert: %s", s.sql)
	}
	cols := strings.Split(s.sql[open+1:closeAt], ", ")
	out := map[string]any{}
	for i, c := range cols {
		out[strings.Trim(c, `"`)] = s.args[i]
	}
	return out
}

func TestStampSessionSetsTheHeldValuesAndLeavesAMissingOneOut(t *testing.T) {
	row := Row{"external_id": "o-1"}
	got := stampSession(map[string]string{"owner_account": "account_id", "plan_name": "plan"}, map[string]any{"account_id": "acct-42"}, row)
	if got["owner_account"] != "acct-42" {
		t.Errorf("owner_account = %v", got["owner_account"])
	}
	if _, set := got["plan_name"]; set {
		t.Error("a value the connection lacks must leave the column out")
	}
	if _, set := row["owner_account"]; set {
		t.Error("the caller's row was changed")
	}
}

func TestStampSessionLeavesARowWithNoFromSessionAsItIs(t *testing.T) {
	row := Row{"external_id": "o-1"}
	if got := stampSession(nil, map[string]any{"account_id": "x"}, row); len(got) != 1 {
		t.Errorf("row = %v", got)
	}
}

func TestStampSessionSendsANumberAsTextAndSkipsANull(t *testing.T) {
	values := map[string]any{"account_id": json.Number("9007199254740993"), "plan": nil}
	got := stampSession(map[string]string{"owner_account": "account_id", "plan_name": "plan"}, values, Row{})
	if got["owner_account"] != "9007199254740993" {
		t.Errorf("owner_account = %#v", got["owner_account"])
	}
	if _, set := got["plan_name"]; set {
		t.Error("a null value is not a value")
	}
}

func TestUsesSessionLooksAtTheModelAndItsChildren(t *testing.T) {
	if usesSession(orderSource()) {
		t.Error("a model with no fromSession uses no session")
	}
	onlyChild := orderSource()
	onlyChild.Children[0].Columns.FromSession = map[string]string{"c": "n"}
	if !usesSession(onlyChild) || !usesSession(stampedOrders()) {
		t.Error("fromSession on a child or on the model counts")
	}
}

func TestLoadSessionReadsNothingUnlessTheModelNeedsIt(t *testing.T) {
	ctx := context.Background()
	values := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	if got, err := loadSession(ctx, values, orderSource(), testTenant); got != nil || err != nil || values.total() != 0 {
		t.Errorf("a model with no fromSession: %v %v %d reads", got, err, values.total())
	}
	if got, err := loadSession(ctx, nil, stampedOrders(), testTenant); got != nil || err != nil {
		t.Errorf("no source of values: %v %v", got, err)
	}
	got, err := loadSession(ctx, values, stampedOrders(), testTenant)
	if err != nil || got["account_id"] != "acct-42" || values.total() != 1 {
		t.Errorf("got %v %v after %d reads", got, err, values.total())
	}
}

func TestACachedContextReadsEachTenantOnce(t *testing.T) {
	ctx := withSessionCache(context.Background())
	values := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	values.byTen["other.example.test"] = map[string]any{"account_id": "acct-7"}
	for range 3 {
		if _, err := loadSession(ctx, values, stampedOrders(), testTenant); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := loadSession(ctx, values, stampedOrders(), "other.example.test"); got["account_id"] != "acct-7" {
		t.Errorf("another tenant got %v", got)
	}
	if values.reads[testTenant] != 1 || values.reads["other.example.test"] != 1 {
		t.Errorf("reads = %v, want one per tenant", values.reads)
	}
}

func TestAFailedReadIsReportedAndNotCached(t *testing.T) {
	ctx := withSessionCache(context.Background())
	values := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	values.failOn = errors.New("database down")
	if _, err := loadSession(ctx, values, stampedOrders(), testTenant); err == nil {
		t.Fatal("a failed read was hidden")
	}
	values.failOn = nil
	if got, err := loadSession(ctx, values, stampedOrders(), testTenant); err != nil || got["account_id"] != "acct-42" {
		t.Errorf("the next read should try again: %v %v", got, err)
	}
}

func TestApplyRowsStampsTheRowAndItsChildrenFromTheSession(t *testing.T) {
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "v", Session: map[string]any{"account_id": "acct-42"}}
	if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, stampedOrders(), in); err != nil {
		t.Fatal(err)
	}
	ins := inserts(db)
	if len(ins) != 3 {
		t.Fatalf("inserts = %d, want the order and two items", len(ins))
	}
	for _, s := range ins {
		if cols := insertedColumns(t, s); cols["owner_account"] != "acct-42" || cols["account"] != testTenant {
			t.Errorf("columns = %v", cols)
		}
	}
}

func TestARowWhoseConnectionLacksTheValueIsWrittenWithoutTheColumn(t *testing.T) {
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "v"}
	if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, stampedOrders(), in); err != nil {
		t.Fatal(err)
	}
	for _, s := range inserts(db) {
		if _, set := insertedColumns(t, s)["owner_account"]; set {
			t.Errorf("the column was written with no value: %s", s.sql)
		}
	}
}

func TestEventsOfOneTenantInABatchReadTheirValuesOnceAndStampTheRows(t *testing.T) {
	r := newRig(t, acmeSet(false, stampedOrders()))
	values := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	r.p.cfg.Values = values
	evs := []store.Event{newEvent("orders/save", orderBody), newEvent("orders/save", orderBody), newEvent("orders/save", orderBody)}
	for _, ev := range evs {
		r.store.add(ev)
	}
	if n, err := r.p.RunOnce(context.Background()); err != nil || n != 3 {
		t.Fatalf("RunOnce = %d %v", n, err)
	}
	if values.reads[testTenant] != 1 {
		t.Errorf("reads = %d, want one for the whole batch", values.reads[testTenant])
	}
	ins := inserts(r.db)
	if len(ins) != 9 {
		t.Fatalf("inserts = %d, want 3 events of 3 rows", len(ins))
	}
	for _, s := range ins {
		if insertedColumns(t, s)["owner_account"] != "acct-42" {
			t.Errorf("a row went without the value: %s", s.sql)
		}
	}
}

func TestAnEventWhoseValuesCannotBeReadIsRetriedAndWritesNothing(t *testing.T) {
	r := newRig(t, acmeSet(false, stampedOrders()))
	values := newFakeValues(testTenant, nil)
	values.failOn = errors.New("database down")
	r.p.cfg.Values = values
	got := r.run(t, newEvent("orders/save", orderBody))
	if got.state == store.EventDone || got.state == store.EventDead || r.db.begun != 0 {
		t.Errorf("state = %s begun = %d, want a retry with nothing written", got.state, r.db.begun)
	}
}

func TestARefetchedRecordIsStampedToo(t *testing.T) {
	src := stampedOrders()
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/orders/{id}"}, At: "data.order"}
	r := newRig(t, acmeSet(true, src))
	r.p.cfg.Values = newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	r.caller.reply = jsonReply(200, `{"data":{"order":{"id":"o-1","updated_at":"2026-12-05","total":"1"}}}`)
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	ins := inserts(r.db)
	if len(ins) == 0 || insertedColumns(t, ins[0])["owner_account"] != "acct-42" {
		t.Errorf("inserts = %+v", ins)
	}
}

func TestTheFirstCopyReadsValuesOncePerPageAndStampsEveryRow(t *testing.T) {
	src := listSource()
	src.Columns.FromSession = map[string]string{"owner_account": "account_id"}
	rg := ordersRig(src)
	values := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	rg.r.cfg.Values = values
	rg.caller.reply = pagesReply(listBody(true, "c1", "a", "b"), listBody(false, "", "c"))
	rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	ins := inserts(rg.db)
	if len(ins) != 3 || values.reads[testTenant] != 2 {
		t.Fatalf("inserts = %d, reads = %d, want 3 rows and one read per page", len(ins), values.reads[testTenant])
	}
	for _, s := range ins {
		if insertedColumns(t, s)["owner_account"] != "acct-42" {
			t.Errorf("a copied row went without the value: %s", s.sql)
		}
	}
}

func TestAFirstCopyPageWhoseValuesCannotBeReadSavesNothing(t *testing.T) {
	src := listSource()
	src.Columns.FromSession = map[string]string{"owner_account": "account_id"}
	rg := ordersRig(src)
	values := newFakeValues(testTenant, nil)
	values.failOn = errors.New("database down")
	rg.r.cfg.Values = values
	rg.caller.reply = pagesReply(listBody(false, "", "a"))
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if len(inserts(rg.db)) != 0 || row.status != store.SyncDue {
		t.Errorf("inserts = %d, row = %s", len(inserts(rg.db)), row.status)
	}
}

func TestANightlyChangesPassStampsEveryRow(t *testing.T) {
	src := changesSource()
	src.Columns.FromSession = map[string]string{"owner_account": "account_id"}
	rg := changesRig(src)
	rg.r.cfg.Values = newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	rg.reply(pagesReply(changesBody(false, "", "a@"+day2)))
	rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	ins := inserts(rg.db)
	if len(ins) != 1 || insertedColumns(t, ins[0])["owner_account"] != "acct-42" {
		t.Errorf("inserts = %+v", ins)
	}
}

func TestASweepStampsTheRowsItSavesAgainAndReadsValuesOnlyThen(t *testing.T) {
	src := sweepSource()
	src.Columns.FromSession = map[string]string{"owner_account": "account_id"}
	rg, _ := sweepRig(src)
	values := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	rg.r.cfg.Values = values
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), jsonReply(200, orderRefetchBody("b"))))
	rg.tick(t)
	ins := inserts(rg.db)
	if len(ins) != 1 || insertedColumns(t, ins[0])["owner_account"] != "acct-42" || values.total() != 1 {
		t.Errorf("inserts = %+v reads = %d", ins, values.total())
	}

	none, _ := sweepRig(src)
	idle := newFakeValues(testTenant, map[string]any{"account_id": "acct-42"})
	none.r.cfg.Values = idle
	none.db.query = localIDsFrom("a", "b")
	none.reply(sweepReply(pagesReply(listBody(false, "", "a")), status(404)))
	none.tick(t)
	if idle.total() != 0 {
		t.Errorf("a sweep that saves nothing read the values %d times", idle.total())
	}
}

func TestASweepWhoseValuesCannotBeReadKeepsTheRowAndSavesNothing(t *testing.T) {
	src := sweepSource()
	src.Columns.FromSession = map[string]string{"owner_account": "account_id"}
	rg, _ := sweepRig(src)
	values := newFakeValues(testTenant, nil)
	values.failOn = errors.New("database down")
	rg.r.cfg.Values = values
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), jsonReply(200, orderRefetchBody("b"))))
	rg.tick(t)
	if len(inserts(rg.db)) != 0 || len(deletes(rg.db)) != 0 {
		t.Errorf("inserts = %v deletes = %v", inserts(rg.db), deletes(rg.db))
	}
}
