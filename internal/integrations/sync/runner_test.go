package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const otherTenant = "account-2.example.test"

// listSource is orderSource as the first copy reads it: records come from a list and carry no children.
func listSource() spec.Source {
	src := orderSource()
	src.Children = nil
	src.FirstCopy = &spec.Listing{
		Request: spec.RequestSpec{
			Method: "POST", Path: "/graphql",
			GraphQL:   "query ($after: String) { orders(after: $after) { nodes { id } } }",
			Variables: map[string]json.RawMessage{"first": json.RawMessage("50")},
		},
		Items: "data.orders.nodes",
		Page:  spec.PageSpec{Style: spec.PageGraphQLCursor, PageInfo: "data.orders.pageInfo", Variable: "after"},
	}
	return src
}

func copySet(sources map[string]spec.Source) *spec.Set {
	return &spec.Set{
		Integrations: map[string]spec.Integration{"acme": {Name: "acme"}},
		Sources:      sources,
	}
}

// singleSource is orderSource as a first copy that reads one object from a single-object listing.
func singleSource() spec.Source {
	src := orderSource()
	src.Children = nil
	src.FirstCopy = &spec.Listing{
		Request: spec.RequestSpec{Method: "GET", Path: "/account"},
		Items:   "data.account",
		Page:    spec.PageSpec{Style: spec.PageSingle},
	}
	return src
}

// singleBody is one order object at the single-object listing's items path.
func singleBody(id string) string {
	return fmt.Sprintf(`{"data":{"account":{"id":%q,"updated_at":"2026-12-01T00:00:00Z","total":5,"status":"open"}}}`, id)
}

// listBody is one page of orders: more says whether another follows, end is where it ends.
func listBody(more bool, end string, ids ...string) string {
	nodes := make([]string, len(ids))
	for i, id := range ids {
		nodes[i] = fmt.Sprintf(`{"id":%q,"updated_at":"2026-12-01T00:00:00Z","total":5,"status":"open"}`, id)
	}
	cursor := "null"
	if end != "" {
		cursor = strconv.Quote(end)
	}
	return fmt.Sprintf(`{"data":{"orders":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":%s}}}}`,
		strings.Join(nodes, ","), more, cursor)
}

// pagesReply answers each call with the next page, and the last page for any call after.
func pagesReply(pages ...string) func(callRecord) (*pacing.Response, error) {
	var mu gosync.Mutex
	i := 0
	return func(callRecord) (*pacing.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		body := pages[min(i, len(pages)-1)]
		i++
		return &pacing.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte(body)}, nil
	}
}

func throttled(seconds string) *pacing.Response {
	return &pacing.Response{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {seconds}}}
}

// copyRowState is a sync_state row and how it stands.
type copyRowState struct {
	store.SyncRow
	status string
	due    time.Time
	reason string
}

// fakeSync is the sync_state table. A claim takes at most one due row per tenant and none for a tenant
// that has a row running, as the real statement does.
type fakeSync struct {
	mu           gosync.Mutex
	rows         []*copyRowState
	now          time.Time
	leader       bool
	claimSizes   []int
	ensured      [][]string
	reconciled   [][]string
	progress     []string
	claimErr     error
	ensureErr    error
	reconcileErr error
	progressErr  error
	writeErr     error
}

func (f *fakeSync) add(integration, tenant, table, cursor string) *copyRowState {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := &copyRowState{
		SyncRow: store.SyncRow{SyncKey: store.SyncKey{Integration: integration, Tenant: tenant, Table: table, Phase: store.PhaseFirstCopy}, Cursor: cursor},
		status:  store.SyncDue, due: f.now,
	}
	f.rows = append(f.rows, row)
	return row
}

func (f *fakeSync) find(k store.SyncKey) *copyRowState {
	for _, r := range f.rows {
		if r.SyncKey == k {
			return r
		}
	}
	return nil
}

func (f *fakeSync) EnsureSyncState(_ context.Context, integration, tenant string, tables []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensured = append(f.ensured, tables)
	if f.ensureErr != nil {
		return f.ensureErr
	}
	for _, table := range tables {
		k := store.SyncKey{Integration: integration, Tenant: tenant, Table: table, Phase: store.PhaseFirstCopy}
		switch row := f.find(k); {
		case row == nil:
			f.rows = append(f.rows, &copyRowState{SyncRow: store.SyncRow{SyncKey: k}, status: store.SyncDue, due: f.now})
		case row.status == store.SyncDue && row.due.After(f.now):
			row.due, row.Attempts = f.now, 0
		}
	}
	return nil
}

func (f *fakeSync) EnsureMissingSyncState(_ context.Context, integration string, tables []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconciled = append(f.reconciled, append([]string{integration}, tables...))
	return f.reconcileErr
}

func (f *fakeSync) ClaimSync(_ context.Context, limit int, _ time.Duration) ([]store.SyncRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	busy := map[string]bool{}
	for _, r := range f.rows {
		if r.status == store.SyncRunning {
			busy[r.Integration+"/"+r.Tenant] = true
		}
	}
	var out []store.SyncRow
	for _, r := range f.rows {
		key := r.Integration + "/" + r.Tenant
		if len(out) == limit || r.status != store.SyncDue || r.due.After(f.now) || busy[key] {
			continue
		}
		busy[key] = true
		r.status = store.SyncRunning
		out = append(out, r.SyncRow)
	}
	f.claimSizes = append(f.claimSizes, len(out))
	return out, nil
}

func (f *fakeSync) SaveSyncProgress(_ context.Context, k store.SyncKey, cursor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.progressErr != nil {
		return f.progressErr
	}
	f.find(k).Cursor = cursor
	f.progress = append(f.progress, cursor)
	return nil
}

func (f *fakeSync) settle(k store.SyncKey, status string, due time.Time, attempts int, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	row := f.find(k)
	row.status, row.reason = status, reason
	if !due.IsZero() {
		row.due = due
	}
	if status == store.SyncDue {
		row.Attempts = attempts
	}
	if status == store.SyncIdle {
		row.Cursor = ""
	}
	return nil
}

func (f *fakeSync) FinishSync(_ context.Context, k store.SyncKey) error {
	return f.settle(k, store.SyncIdle, time.Time{}, 0, "")
}

func (f *fakeSync) DeferSync(_ context.Context, k store.SyncKey, next time.Time, attempts int, reason string) error {
	return f.settle(k, store.SyncDue, next, attempts, reason)
}

func (f *fakeSync) FailSync(_ context.Context, k store.SyncKey, reason string) error {
	return f.settle(k, store.SyncFailed, time.Time{}, 0, reason)
}

func (f *fakeSync) WithLeader(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if !f.leader {
		return false, nil
	}
	return true, fn(ctx)
}

// copyRig is a runner over fakes.
type copyRig struct {
	r      *Runner
	st     *fakeSync
	db     *fakeDB
	caller *fakeCaller
	logs   *logtest.Hook
	mu     gosync.Mutex
	slept  []time.Duration
}

func newCopyRig(set *spec.Set) *copyRig {
	rg := &copyRig{st: &fakeSync{now: t0, leader: true}, db: &fakeDB{}, caller: &fakeCaller{}}
	logger, hook := logtest.NewNullLogger()
	rg.logs = hook
	rg.r = NewRunner(RunnerConfig{
		Store: rg.st, DB: rg.db, Set: func() *spec.Set { return set }, Caller: rg.caller, Schema: "workspace",
		Now: func() time.Time { return t0 },
		Sleep: func(_ context.Context, d time.Duration) error {
			rg.mu.Lock()
			defer rg.mu.Unlock()
			rg.slept = append(rg.slept, d)
			return nil
		},
		Log: logrus.NewEntry(logger),
	})
	return rg
}

func ordersRig(src spec.Source) *copyRig {
	return newCopyRig(copySet(map[string]spec.Source{"orders": src}))
}

func (rg *copyRig) tick(t *testing.T) {
	t.Helper()
	if _, err := rg.r.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

func inserts(db *fakeDB) []stmt {
	var out []stmt
	for _, s := range db.writes() {
		if strings.HasPrefix(s.sql, "INSERT INTO") {
			out = append(out, s)
		}
	}
	return out
}

func TestTheFirstCopyPagesThroughEveryPageAndSavesEachCursor(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = pagesReply(listBody(true, "c1", "a", "b"), listBody(true, "c2", "c"), listBody(false, "", "d"))
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if row.status != store.SyncIdle || row.Cursor != "" {
		t.Errorf("row = %s cursor %q, want idle with no cursor", row.status, row.Cursor)
	}
	if got := strings.Join(rg.st.progress, ","); got != "c1,c2" {
		t.Errorf("cursors saved after pages = %q, want c1,c2", got)
	}
	ins := inserts(rg.db)
	if len(ins) != 4 || rg.db.commits != 3 {
		t.Fatalf("inserts = %d, commits = %d, want 4 and 3", len(ins), rg.db.commits)
	}
	if ins[0].args[0] != testTenant || ins[0].args[1] != "a" || !strings.Contains(ins[0].sql, `"workspace"."orders"`) {
		t.Errorf("first insert = %s %v", ins[0].sql, ins[0].args)
	}
	if len(rg.caller.calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(rg.caller.calls))
	}
	first, second := rg.caller.calls[0], rg.caller.calls[1]
	if _, set := first.req.Variables["after"]; set || string(first.req.Variables["first"]) != "50" || first.vars[spec.VarCursor] != "" {
		t.Errorf("first request = %+v %v", first.req.Variables, first.vars)
	}
	if string(second.req.Variables["after"]) != `"c1"` || second.vars[spec.VarCursor] != "c1" || second.tenant != testTenant || second.integration != "acme" {
		t.Errorf("second request = %+v %v", second.req.Variables, second.vars)
	}
	if string(rg.caller.calls[2].req.Variables["after"]) != `"c2"` {
		t.Errorf("third request = %+v", rg.caller.calls[2].req.Variables)
	}
}

func TestASingleObjectFirstCopyFetchesOnceWithNoCursorAndSavesTheObject(t *testing.T) {
	rg := ordersRig(singleSource())
	rg.caller.reply = pagesReply(singleBody("a"))
	row := rg.st.add("acme", testTenant, "orders", "stale")
	rg.tick(t)
	if row.status != store.SyncIdle || row.Cursor != "" {
		t.Errorf("row = %s cursor %q, want idle with no cursor", row.status, row.Cursor)
	}
	if len(rg.caller.calls) != 1 {
		t.Fatalf("calls = %d, want one", len(rg.caller.calls))
	}
	call := rg.caller.calls[0]
	if len(call.req.Variables) != 0 || len(call.vars) != 0 {
		t.Errorf("request variables = %v, placeholder vars = %v, want no cursor variable", call.req.Variables, call.vars)
	}
	if len(rg.st.progress) != 0 {
		t.Errorf("cursors saved = %v, want none", rg.st.progress)
	}
	ins := inserts(rg.db)
	if len(ins) != 1 || ins[0].args[1] != "a" || rg.db.commits != 1 {
		t.Errorf("inserts = %d commits = %d %+v", len(ins), rg.db.commits, ins)
	}
}

func TestASingleObjectFirstCopyRefusesAnAnswerWithoutAnObject(t *testing.T) {
	for name, body := range map[string]string{
		"missing":    `{"data":{}}`,
		"wrong type": `{"data":{"account":[]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			rg := ordersRig(singleSource())
			rg.caller.reply = okBody(body)
			row := rg.st.add("acme", testTenant, "orders", "")
			rg.tick(t)
			if row.status != store.SyncFailed || !strings.Contains(row.reason, "no list") || len(rg.caller.calls) != 1 || rg.db.commits != 0 {
				t.Errorf("row = %s %q calls %d commits %d", row.status, row.reason, len(rg.caller.calls), rg.db.commits)
			}
		})
	}
}

func TestANewTenantSchedulesASingleObjectFirstCopy(t *testing.T) {
	rg := newCopyRig(copySet(map[string]spec.Source{"orders": singleSource()}))
	rg.r.OnNewTenant(context.Background(), "acme", testTenant)
	if len(rg.st.ensured) != 1 || strings.Join(rg.st.ensured[0], ",") != "orders" {
		t.Errorf("ensured = %v, want orders", rg.st.ensured)
	}
}

func TestACopyResumesFromTheSavedCursor(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = pagesReply(listBody(true, "c3", "x"), listBody(false, "", "y"))
	row := rg.st.add("acme", testTenant, "orders", "c2")
	rg.tick(t)
	if len(rg.caller.calls) != 2 || string(rg.caller.calls[0].req.Variables["after"]) != `"c2"` {
		t.Fatalf("calls = %+v, want a first request that carries the saved cursor c2", rg.caller.calls)
	}
	if row.status != store.SyncIdle || len(inserts(rg.db)) != 2 {
		t.Errorf("row = %s, inserts = %d", row.status, len(inserts(rg.db)))
	}
}

func TestAnOlderListRecordDoesNotReplaceANewerRow(t *testing.T) {
	rg := ordersRig(listSource())
	rg.db.exec = func(s stmt) (int64, error) {
		if strings.HasPrefix(s.sql, "INSERT INTO") {
			return 0, nil // the stored row is newer: the guarded update touched nothing
		}
		return 1, nil
	}
	rg.caller.reply = pagesReply(listBody(false, "", "a"))
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	ins := inserts(rg.db)
	if len(ins) != 1 || !strings.Contains(ins[0].sql, `EXCLUDED."updated" >= t."updated"`) {
		t.Fatalf("the save must carry the version guard: %+v", ins)
	}
	carried := false
	for _, a := range ins[0].args {
		carried = carried || a == "2026-12-01T00:00:00Z"
	}
	if !carried {
		t.Errorf("the record's own version must travel with it: %v", ins[0].args)
	}
	if row.status != store.SyncIdle {
		t.Errorf("a skipped older record is not a failure: %s %s", row.status, row.reason)
	}
}

func TestAListShapeReadsTheListRecordsOwnPaths(t *testing.T) {
	src := listSource()
	src.FirstCopy.Shape = &spec.ShapeSpec{ID: "node_id", Version: "modified", Map: map[string]string{"total": "amount", "status": "state"}}
	rg := ordersRig(src)
	rg.caller.reply = pagesReply(`{"data":{"orders":{"nodes":[{"node_id":"n1","modified":"2026-12-02T00:00:00Z","amount":9,"state":"paid"}],"pageInfo":{"hasNextPage":false}}}}`)
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	ins := inserts(rg.db)
	if row.status != store.SyncIdle || len(ins) != 1 || ins[0].args[1] != "n1" {
		t.Fatalf("row = %s %s, inserts = %+v", row.status, row.reason, ins)
	}
	seen := map[string]bool{}
	for _, a := range ins[0].args {
		if s, ok := a.(string); ok {
			seen[s] = true
		}
	}
	if !seen["2026-12-02T00:00:00Z"] || !seen["9"] || !seen["paid"] {
		t.Errorf("args = %v", ins[0].args)
	}
}

func TestAShortRateLimitWaitIsWaitedOutAndThePageRetried(t *testing.T) {
	rg := ordersRig(listSource())
	calls := 0
	rg.caller.reply = func(c callRecord) (*pacing.Response, error) {
		calls++
		if calls == 1 {
			return throttled("2"), nil
		}
		return pagesReply(listBody(false, "", "a"))(c)
	}
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if len(rg.slept) != 1 || rg.slept[0] != 2*time.Second || row.status != store.SyncIdle || calls != 2 {
		t.Errorf("slept %v, calls %d, row %s", rg.slept, calls, row.status)
	}
}

func TestALongRateLimitWaitHandsTheRowBackWithoutCountingAFailure(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = func(callRecord) (*pacing.Response, error) { return throttled("120"), nil }
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if len(rg.slept) != 0 {
		t.Errorf("slept %v, a wait over the cap is not slept inline", rg.slept)
	}
	if row.status != store.SyncDue || !row.due.Equal(t0.Add(120*time.Second)) || row.Attempts != 0 {
		t.Errorf("row = %s due %v attempts %d, want due in 120s with no failure counted", row.status, row.due, row.Attempts)
	}
}

func TestARateLimitThatKeepsComingBacksOffAfterAFewWaits(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = func(callRecord) (*pacing.Response, error) { return throttled(""), nil }
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if len(rg.slept) != maxInlineWaits || rg.slept[0] != baseBackoff {
		t.Errorf("slept %v, want %d waits of %v", rg.slept, maxInlineWaits, baseBackoff)
	}
	if row.status != store.SyncDue || !row.due.After(t0) {
		t.Errorf("row = %s due %v", row.status, row.due)
	}
}

func TestARateLimitWaitThatIsCutShortEndsTheCopyWithoutAnOutcome(t *testing.T) {
	rg := ordersRig(listSource())
	ctx, cancel := context.WithCancel(context.Background())
	rg.r.cfg.Sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	rg.caller.reply = func(callRecord) (*pacing.Response, error) { return throttled("1"), nil }
	row := rg.st.add("acme", testTenant, "orders", "")
	if _, err := rg.r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if row.status != store.SyncRunning {
		t.Errorf("row = %s: a copy cut off by shutdown stays running until its lease ends", row.status)
	}
}

func TestARefusedKeyStopsTheCopyAndLeavesItDueForTheNextSignIn(t *testing.T) {
	for name, reply := range map[string]func(callRecord) (*pacing.Response, error){
		"401":          func(callRecord) (*pacing.Response, error) { return &pacing.Response{Status: 401}, nil },
		"needs_reauth": func(callRecord) (*pacing.Response, error) { return nil, connections.ErrNeedsReauth },
		"no key yet":   func(callRecord) (*pacing.Response, error) { return nil, connections.ErrNoConnection },
	} {
		t.Run(name, func(t *testing.T) {
			rg := ordersRig(listSource())
			rg.caller.reply = reply
			row := rg.st.add("acme", testTenant, "orders", "c1")
			row.Attempts = 2
			rg.tick(t)
			if row.status != store.SyncDue || !row.due.Equal(t0.Add(reauthDelay)) || row.Attempts != 2 || row.Cursor != "c1" {
				t.Fatalf("row = %s due %v attempts %d cursor %q: want due later, nothing lost", row.status, row.due, row.Attempts, row.Cursor)
			}
			if len(rg.db.statements()) != 0 {
				t.Error("nothing may be written for a refused key")
			}
			rg.tick(t)
			if len(rg.caller.calls) != 1 {
				t.Errorf("a stopped copy must not retry before the next sign-in: %d calls", len(rg.caller.calls))
			}
			rg.caller.reply = pagesReply(listBody(false, "", "a"))
			rg.r.OnNewTenant(context.Background(), "acme", testTenant)
			rg.tick(t)
			if row.status != store.SyncIdle || len(inserts(rg.db)) != 1 {
				t.Errorf("after the sign-in row = %s, inserts %d", row.status, len(inserts(rg.db)))
			}
		})
	}
}

func okBody(body string) func(callRecord) (*pacing.Response, error) {
	return func(callRecord) (*pacing.Response, error) {
		return &pacing.Response{Status: 200, Header: http.Header{}, Body: []byte(body)}, nil
	}
}

func statusOnly(status int) func(callRecord) (*pacing.Response, error) {
	return func(callRecord) (*pacing.Response, error) { return &pacing.Response{Status: status}, nil }
}

func TestAFailureNoRetryCanCureMarksTheRowFailedWithAReason(t *testing.T) {
	cases := map[string]struct {
		reply func(callRecord) (*pacing.Response, error)
		want  string
	}{
		"refused":          {statusOnly(404), "answered 404"},
		"not json":         {okBody("oops"), "not JSON"},
		"no items":         {okBody(`{"data":{}}`), "no list"},
		"items not a list": {okBody(`{"data":{"orders":{"nodes":{},"pageInfo":{}}}}`), "no list"},
		"no page info":     {okBody(`{"data":{"orders":{"nodes":[]}}}`), "pageInfo"},
		"no id":            {okBody(`{"data":{"orders":{"nodes":[{"updated_at":"x"}],"pageInfo":{"hasNextPage":false}}}}`), "no id"},
		"no version":       {okBody(`{"data":{"orders":{"nodes":[{"id":"a"}],"pageInfo":{"hasNextPage":false}}}}`), "no version"},
		"cursor missing":   {okBody(listBody(true, "", "a")), "cursor"},
		"removed":          {func(callRecord) (*pacing.Response, error) { return nil, connections.ErrRemoved }, "removed"},
		"not configured":   {func(callRecord) (*pacing.Response, error) { return nil, connections.ErrNotConfigured }, "no connection settings"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rg := ordersRig(listSource())
			rg.caller.reply = tc.reply
			row := rg.st.add("acme", testTenant, "orders", "")
			rg.tick(t)
			if row.status != store.SyncFailed || !strings.Contains(row.reason, tc.want) {
				t.Errorf("row = %s %q, want failed mentioning %q", row.status, row.reason, tc.want)
			}
			if want := map[bool]int{true: 1, false: 0}[name == "cursor missing"]; rg.db.commits != want {
				t.Errorf("commits = %d, want %d: a page that cannot be saved is never committed", rg.db.commits, want)
			}
		})
	}
}

func TestACursorThatDoesNotAdvanceEndsTheCopy(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = okBody(listBody(true, "c1", "a"))
	row := rg.st.add("acme", testTenant, "orders", "c1")
	rg.tick(t)
	if row.status != store.SyncFailed || !strings.Contains(row.reason, "did not advance") || len(rg.caller.calls) != 1 {
		t.Errorf("row = %s %q calls %d", row.status, row.reason, len(rg.caller.calls))
	}
}

func TestAFailureThatMayClearIsRetriedAfterABackoff(t *testing.T) {
	cases := map[string]func(callRecord) (*pacing.Response, error){
		"server fault":   statusOnly(503),
		"query errors":   okBody(`{"errors":[{"message":"throttled"}]}`),
		"transport down": func(callRecord) (*pacing.Response, error) { return nil, errors.New("connection reset") },
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			rg := ordersRig(listSource())
			rg.caller.reply = reply
			row := rg.st.add("acme", testTenant, "orders", "c1")
			rg.tick(t)
			if row.status != store.SyncDue || row.Attempts != 1 || !row.due.Equal(t0.Add(baseBackoff)) || row.reason == "" || row.Cursor != "c1" {
				t.Errorf("row = %s attempts %d due %v reason %q cursor %q", row.status, row.Attempts, row.due, row.reason, row.Cursor)
			}
		})
	}
}

func TestTheBackoffGrowsAndTheRowFailsAfterTheLastAttempt(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = statusOnly(500)
	row := rg.st.add("acme", testTenant, "orders", "")
	row.Attempts = 3
	rg.tick(t)
	if row.status != store.SyncDue || row.Attempts != 4 || !row.due.Equal(t0.Add(8*time.Second)) {
		t.Errorf("row = %s attempts %d due %v, want the fourth attempt 8s out", row.status, row.Attempts, row.due)
	}
	last := rg.st.add("acme", otherTenant, "orders", "")
	last.Attempts = maxCopyAttempts - 1
	rg.tick(t)
	if last.status != store.SyncFailed || !strings.Contains(last.reason, "gave up after 8 attempts") {
		t.Errorf("last = %s %q", last.status, last.reason)
	}
}

func TestAPageSavedSinceTheLastFailureRestartsTheCount(t *testing.T) {
	rg := ordersRig(listSource())
	calls := 0
	rg.caller.reply = func(c callRecord) (*pacing.Response, error) {
		calls++
		if calls == 1 {
			return pagesReply(listBody(true, "c1", "a"))(c)
		}
		return &pacing.Response{Status: 500}, nil
	}
	row := rg.st.add("acme", testTenant, "orders", "")
	row.Attempts = 6
	rg.tick(t)
	if row.status != store.SyncDue || row.Attempts != 1 || row.Cursor != "c1" {
		t.Errorf("row = %s attempts %d cursor %q: a saved page means progress", row.status, row.Attempts, row.Cursor)
	}
}

func TestDatabaseFailuresAreSortedByWhetherARetryCouldHelp(t *testing.T) {
	cases := map[string]struct {
		setup  func(*fakeDB)
		status string
	}{
		"bad data":      {func(d *fakeDB) { d.exec = failingInsert(&pgconn.PgError{Code: "23505", Message: "duplicate"}) }, store.SyncFailed},
		"connection":    {func(d *fakeDB) { d.exec = failingInsert(&pgconn.PgError{Code: "08006", Message: "down"}) }, store.SyncDue},
		"begin":         {func(d *fakeDB) { d.beginErr = errors.New("pool closed") }, store.SyncDue},
		"role":          {func(d *fakeDB) { d.roleErr = errors.New("no such role") }, store.SyncDue},
		"commit":        {func(d *fakeDB) { d.commit = errors.New("commit failed") }, store.SyncDue},
		"another error": {func(d *fakeDB) { d.exec = failingInsert(errors.New("boom")) }, store.SyncDue},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rg := ordersRig(listSource())
			tc.setup(rg.db)
			rg.caller.reply = pagesReply(listBody(false, "", "a"))
			row := rg.st.add("acme", testTenant, "orders", "")
			rg.tick(t)
			if row.status != tc.status {
				t.Errorf("row = %s %q, want %s", row.status, row.reason, tc.status)
			}
		})
	}
}

func failingInsert(err error) func(stmt) (int64, error) {
	return func(s stmt) (int64, error) {
		if strings.HasPrefix(s.sql, "INSERT INTO") {
			return 0, err
		}
		return 1, nil
	}
}

func TestAFailureToSaveTheCursorRetriesTheCopy(t *testing.T) {
	rg := ordersRig(listSource())
	rg.st.progressErr = errors.New("table locked")
	rg.caller.reply = pagesReply(listBody(true, "c1", "a"), listBody(false, "", "b"))
	row := rg.st.add("acme", testTenant, "orders", "")
	row.Attempts = 3
	rg.tick(t)
	if row.status != store.SyncDue || row.Attempts != 1 {
		t.Errorf("row = %s attempts %d", row.status, row.Attempts)
	}
}

func TestAModelThatCannotBeCopiedAnyMoreFailsWithTheReason(t *testing.T) {
	noVersion := listSource()
	noVersion.Version = &spec.Version{Envelope: "event.updated_at"}
	idStyle := listSource()
	idStyle.FirstCopy.Page = spec.PageSpec{Style: spec.PageIDCursor, Param: "after"}
	noCopy := listSource()
	noCopy.FirstCopy = nil
	cases := map[string]struct {
		sources map[string]spec.Source
		want    string
	}{
		"gone from the manifest": {map[string]spec.Source{}, "no longer declares"},
		"no first copy":          {map[string]spec.Source{"orders": noCopy}, "no longer declares"},
		"page style not built":   {map[string]spec.Source{"orders": idStyle}, "not available"},
		"no version on a list":   {map[string]spec.Source{"orders": noVersion}, "version path"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rg := newCopyRig(copySet(tc.sources))
			row := rg.st.add("acme", testTenant, "orders", "")
			rg.tick(t)
			if row.status != store.SyncFailed || !strings.Contains(row.reason, tc.want) || len(rg.caller.calls) != 0 {
				t.Errorf("row = %s %q calls %d, want failed mentioning %q before any call", row.status, row.reason, len(rg.caller.calls), tc.want)
			}
		})
	}
}

func TestAShapeCanSupplyTheVersionPathAnEventSourceReadsElsewhere(t *testing.T) {
	src := listSource()
	src.Version = &spec.Version{Header: "X-Version"}
	src.FirstCopy.Shape = &spec.ShapeSpec{Version: "updated_at"}
	rg := ordersRig(src)
	rg.caller.reply = pagesReply(listBody(false, "", "a"))
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if row.status != store.SyncIdle {
		t.Errorf("row = %s %q", row.status, row.reason)
	}
}

func TestAnOutcomeThatCannotBeStoredIsLoggedAndNothingElse(t *testing.T) {
	rg := ordersRig(listSource())
	rg.st.writeErr = errors.New("table locked")
	rg.caller.reply = pagesReply(listBody(false, "", "a"))
	rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	found := false
	for _, e := range rg.logs.AllEntries() {
		found = found || (e.Data["status"] == "unrecorded" && e.Level == logrus.ErrorLevel)
	}
	if !found {
		t.Error("an outcome that could not be stored must be logged")
	}
}

func TestLogsCarryOnlyIntegrationTenantModelPagesAndStatus(t *testing.T) {
	rg := ordersRig(listSource())
	rg.caller.reply = pagesReply(listBody(true, "c1", "a"), listBody(false, "", "b"))
	rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	entries := rg.logs.AllEntries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	e := entries[0]
	// The pass's phase and its row count are names and numbers; nothing a row holds is logged.
	if len(e.Data) != 7 || e.Data["integration"] != "acme" || e.Data["tenant"] != testTenant ||
		e.Data["model"] != "orders" || e.Data["phase"] != store.PhaseFirstCopy ||
		e.Data["pages"] != 2 || e.Data["rows"] != 0 || e.Data["status"] != "done" {
		t.Errorf("fields = %v", e.Data)
	}
}

func TestOneCopyRunsPerTenantAtATimeAndTenantsRunSideBySide(t *testing.T) {
	src := listSource()
	rg := newCopyRig(copySet(map[string]spec.Source{"orders": src, "invoices": src}))
	var mu gosync.Mutex
	active, peak := map[string]int{}, map[string]int{}
	rg.caller.reply = func(c callRecord) (*pacing.Response, error) {
		mu.Lock()
		active[c.tenant]++
		peak[c.tenant] = max(peak[c.tenant], active[c.tenant])
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		active[c.tenant]--
		mu.Unlock()
		return okBody(listBody(false, "", "a"))(c)
	}
	a1 := rg.st.add("acme", testTenant, "orders", "")
	a2 := rg.st.add("acme", testTenant, "invoices", "")
	b1 := rg.st.add("acme", otherTenant, "orders", "")
	rg.tick(t)
	for _, r := range []*copyRowState{a1, a2, b1} {
		if r.status != store.SyncIdle {
			t.Errorf("%s/%s = %s %q", r.Tenant, r.Table, r.status, r.reason)
		}
	}
	if peak[testTenant] != 1 || peak[otherTenant] != 1 {
		t.Errorf("peak copies per tenant = %v, want 1 each", peak)
	}
	if fmt.Sprint(rg.st.claimSizes) != "[2 1 0]" {
		t.Errorf("claims = %v, want one row per tenant a round: [2 1 0]", rg.st.claimSizes)
	}
}

func TestOnlyTheLeaderRunsTheCopies(t *testing.T) {
	rg := ordersRig(listSource())
	rg.st.leader = false
	rg.caller.reply = pagesReply(listBody(false, "", "a"))
	row := rg.st.add("acme", testTenant, "orders", "")
	led, err := rg.r.Tick(context.Background())
	if led || err != nil || len(rg.st.claimSizes) != 0 || len(rg.caller.calls) != 0 || row.status != store.SyncDue {
		t.Errorf("led=%v err=%v claims=%v calls=%d row=%s: a replica without the lock must do nothing", led, err, rg.st.claimSizes, len(rg.caller.calls), row.status)
	}
	rg.st.leader = true
	if led, err := rg.r.Tick(context.Background()); !led || err != nil || row.status != store.SyncIdle {
		t.Errorf("led=%v err=%v row=%s", led, err, row.status)
	}
}

func TestAFailureToClaimEndsThePass(t *testing.T) {
	rg := ordersRig(listSource())
	rg.st.claimErr = errors.New("database down")
	if _, err := rg.r.Tick(context.Background()); err == nil {
		t.Error("want the claim failure")
	}
}

func TestShutdownMidCopyLeavesTheRowRunningForItsLeaseToEnd(t *testing.T) {
	rg := ordersRig(listSource())
	ctx, cancel := context.WithCancel(context.Background())
	rg.caller.reply = func(callRecord) (*pacing.Response, error) { cancel(); return nil, context.Canceled }
	row := rg.st.add("acme", testTenant, "orders", "")
	if _, err := rg.r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if row.status != store.SyncRunning {
		t.Errorf("row = %s", row.status)
	}
}

func TestANewTenantGetsAFirstCopyOnlyForModelsThisServerCanCopy(t *testing.T) {
	idStyle := listSource()
	idStyle.FirstCopy.Page = spec.PageSpec{Style: spec.PageIDCursor, Param: "after"}
	plain := listSource()
	plain.FirstCopy = nil
	other := listSource()
	other.Integration = "elsewhere"
	rg := newCopyRig(copySet(map[string]spec.Source{
		"orders": listSource(), "carts": listSource(), "invoices": idStyle, "notes": plain, "stock": other,
	}))
	rg.r.OnNewTenant(context.Background(), "acme", testTenant)
	if len(rg.st.ensured) != 1 || strings.Join(rg.st.ensured[0], ",") != "carts,orders" {
		t.Errorf("ensured = %v, want carts,orders", rg.st.ensured)
	}
	logged := false
	for _, e := range rg.logs.AllEntries() {
		logged = logged || strings.Contains(e.Message, "id-cursor is not available in this server")
	}
	if !logged {
		t.Error("a page style that is not built must be logged")
	}
}

func TestTickReconcilesMissingSourcesForEveryConnectedTenant(t *testing.T) {
	plain := listSource()
	plain.FirstCopy = nil
	rg := newCopyRig(copySet(map[string]spec.Source{
		"orders": listSource(), "carts": listSource(), "notes": plain,
	}))
	rg.tick(t)
	if len(rg.st.reconciled) != 1 || strings.Join(rg.st.reconciled[0], ",") != "acme,carts,orders" {
		t.Errorf("reconciled = %v, want acme,carts,orders", rg.st.reconciled)
	}
}

func TestAFailureToReconcileIsLoggedAndDoesNotEndTheTick(t *testing.T) {
	rg := ordersRig(listSource())
	rg.st.reconcileErr = errors.New("connections table locked")
	rg.caller.reply = pagesReply(listBody(false, "", "a"))
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	if row.status != store.SyncIdle {
		t.Errorf("row = %s, want idle", row.status)
	}
	logged := false
	for _, e := range rg.logs.AllEntries() {
		logged = logged || (e.Message == "new sources could not be scheduled" && e.Data["status"] == "unrecorded")
	}
	if !logged {
		t.Error("want the reconcile failure logged")
	}
}

func TestATenantWithNothingToCopyGetsNoRows(t *testing.T) {
	rg := newCopyRig(copySet(map[string]spec.Source{}))
	rg.r.OnNewTenant(context.Background(), "acme", testTenant)
	if len(rg.st.ensured) != 0 {
		t.Errorf("ensured = %v", rg.st.ensured)
	}
}

func TestAFailureToScheduleIsLoggedAndDoesNotReachTheCaller(t *testing.T) {
	rg := ordersRig(listSource())
	rg.st.ensureErr = errors.New("table locked")
	rg.r.OnNewTenant(context.Background(), "acme", testTenant)
	entries := rg.logs.AllEntries()
	if len(entries) != 1 || entries[0].Data["status"] != "unrecorded" || entries[0].Data["tenant"] != testTenant {
		t.Errorf("entries = %+v", entries)
	}
}

func TestANewConnectionDoesNotRestartACopyThatIsDoneOrRunning(t *testing.T) {
	rg := ordersRig(listSource())
	done := rg.st.add("acme", testTenant, "orders", "")
	done.status = store.SyncIdle
	rg.r.OnNewTenant(context.Background(), "acme", testTenant)
	if done.status != store.SyncIdle {
		t.Errorf("status = %s", done.status)
	}
}

func TestRunnerDefaults(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	if r.cfg.Limit != DefaultCopyLimit || r.cfg.Lease != DefaultCopyLease || r.cfg.Now == nil || r.cfg.Sleep == nil || r.cfg.Log == nil {
		t.Errorf("cfg = %+v", r.cfg)
	}
}

func TestSleepForWaitsAndStopsWithItsContext(t *testing.T) {
	if err := sleepFor(context.Background(), time.Millisecond); err != nil {
		t.Errorf("sleep = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepFor(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep = %v, want canceled", err)
	}
}

func TestRetryWaitReadsSecondsAndCapsThem(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"": baseBackoff, "soon": baseBackoff, "0": baseBackoff, "-3": baseBackoff,
		"5": 5 * time.Second, "100000": maxBackoff,
	} {
		if got := retryWait(header); got != want {
			t.Errorf("retryWait(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestAListedRecordSavesTheChildrenTheListShapePlaces(t *testing.T) {
	src := listSource()
	src.Children = orderSource().Children
	src.FirstCopy.Shape = &spec.ShapeSpec{
		ID: "node_id", Version: "modified", Map: map[string]string{"total": "amount", "status": "state"},
		Children: map[string]spec.ShapeChild{"order_items": {Path: "lines.nodes", ID: "gid|tail", Map: map[string]string{"sku": "code"}}},
	}
	rg := ordersRig(src)
	rg.caller.reply = pagesReply(`{"data":{"orders":{"nodes":[{"node_id":"n1","modified":"2026-12-02T00:00:00Z","amount":9,"state":"paid",
		"lines":{"nodes":[{"gid":"gid://example/Line/7","code":"A"}]}}],"pageInfo":{"hasNextPage":false}}}}`)
	row := rg.st.add("acme", testTenant, "orders", "")
	rg.tick(t)
	var kids []stmt
	for _, s := range inserts(rg.db) {
		if strings.HasPrefix(s.sql, `INSERT INTO "workspace"."order_items"`) {
			kids = append(kids, s)
		}
	}
	if row.status != store.SyncIdle || len(kids) != 1 || kids[0].args[1] != "7" || kids[0].args[2] != "n1" || kids[0].args[3] != "A" {
		t.Fatalf("row = %s %s, child inserts = %+v", row.status, row.reason, kids)
	}
}
