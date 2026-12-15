package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const (
	since0 = "2026-11-30T00:00:00Z"
	day2   = "2026-12-02T00:00:00Z"
	day3   = "2026-12-03T00:00:00Z"
	day5   = "2026-12-05T00:00:00Z"
)

// changesSource is listSource with a nightly changes block that filters by {since}.
func changesSource() spec.Source {
	src := listSource()
	src.Changes = &spec.Changes{
		Style: spec.ChangesUpdatedSince,
		Request: spec.RequestSpec{
			Method: "POST", Path: "/graphql?since={since}", GraphQL: "query ($after: String) { orders(after: $after) { nodes { id } } }",
			Variables: map[string]json.RawMessage{
				"first":  json.RawMessage("50"),
				"filter": json.RawMessage(`"updated_at:>{since}"`),
			},
		},
		Items:  "data.orders.nodes",
		Page:   spec.PageSpec{Style: spec.PageGraphQLCursor, PageInfo: "data.orders.pageInfo", Variable: "after"},
		Cursor: "updated_at",
	}
	return src
}

// changesBody is one page of records, each written "id@time".
func changesBody(more bool, end string, records ...string) string {
	nodes := make([]string, len(records))
	for i, rec := range records {
		id, at, _ := strings.Cut(rec, "@")
		nodes[i] = fmt.Sprintf(`{"id":%q,"updated_at":%q,"total":5,"status":"open"}`, id, at)
	}
	cursor := "null"
	if end != "" {
		cursor = strconv.Quote(end)
	}
	return fmt.Sprintf(`{"data":{"orders":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":%s}}}}`,
		strings.Join(nodes, ","), more, cursor)
}

func changesRig(src spec.Source) *phaseRig {
	return newPhaseRig(copySet(map[string]spec.Source{"orders": src}))
}

func TestNightlyChangesApplyRecordsAndMoveTheHighWaterMark(t *testing.T) {
	src := changesSource()
	rg := changesRig(src)
	rg.reply(pagesReply(
		changesBody(true, "c1", "a@"+day2, "b@"+day5),
		changesBody(false, "", "c@"+day3)))
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	if row.status != store.SyncDue || row.Cursor != day5 || !row.due.Equal(t0.Add(24*time.Hour)) {
		t.Errorf("row = %s cursor %q due %v, want due again in a day with the mark %s", row.status, row.Cursor, row.due, day5)
	}
	if ins := inserts(rg.db); len(ins) != 3 || rg.db.commits != 2 || rg.st.touches != 1 {
		t.Errorf("inserts = %d, commits = %d, touches = %d, want 3, 2, 1", len(ins), rg.db.commits, rg.st.touches)
	}
	first, second := rg.caller.calls[0], rg.caller.calls[1]
	if !strings.Contains(first.req.Path, "since=2026-11-30T00%3A00%3A00Z") || string(first.req.Variables["filter"]) != `"updated_at:>2026-11-30T00:00:00Z"` {
		t.Errorf("first request = %q %v", first.req.Path, first.req.Variables)
	}
	if _, set := first.req.Variables["after"]; set || string(second.req.Variables["after"]) != `"c1"` || string(second.req.Variables["filter"]) != string(first.req.Variables["filter"]) {
		t.Errorf("second request = %v", second.req.Variables)
	}
	if src.Changes.Request.Path != "/graphql?since={since}" || string(src.Changes.Request.Variables["filter"]) != `"updated_at:>{since}"` {
		t.Error("the manifest's own request was changed")
	}
}

func TestAChangesPassSavesThroughTheVersionGuardAndLeavesAnOlderRecordOut(t *testing.T) {
	rg := changesRig(changesSource())
	rg.db.exec = func(s stmt) (int64, error) {
		if strings.HasPrefix(s.sql, "INSERT INTO") {
			return 0, nil // the stored row is newer
		}
		return 1, nil
	}
	rg.reply(pagesReply(changesBody(false, "", "a@"+day2)))
	rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	ins := inserts(rg.db)
	if len(ins) != 1 || !strings.Contains(ins[0].sql, `EXCLUDED."updated" >= t."updated"`) {
		t.Fatalf("the save must carry the version guard: %+v", ins)
	}
}

func TestAPassThatFindsNothingKeepsTheMark(t *testing.T) {
	rg := changesRig(changesSource())
	rg.reply(pagesReply(changesBody(false, "")))
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	if row.Cursor != since0 || row.status != store.SyncDue || len(inserts(rg.db)) != 0 {
		t.Errorf("row = %s cursor %q", row.status, row.Cursor)
	}
}

func TestAChangesPassThatFailsHalfWayStoresNoMark(t *testing.T) {
	rg := changesRig(changesSource())
	calls := 0
	rg.reply(func(callRecord) (*pacing.Response, error) {
		calls++
		if calls == 1 {
			return &pacing.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte(changesBody(true, "c1", "a@"+day5))}, nil
		}
		return &pacing.Response{Status: http.StatusBadGateway, Header: http.Header{}}, nil
	})
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	if row.Cursor != since0 || row.status != store.SyncDue || row.Attempts != 1 || !row.due.Equal(t0.Add(time.Second)) {
		t.Errorf("row = %s cursor %q attempts %d due %v, want the old mark and a retry in a second", row.status, row.Cursor, row.Attempts, row.due)
	}
}

func TestAChangesPassStopsOnA401AndFailsOnAFinalAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		code   int
		want   string
		due    time.Time
		reason string
	}{
		"401":   {http.StatusUnauthorized, store.SyncDue, t0.Add(reauthDelay), "401"},
		"final": {http.StatusBadRequest, store.SyncFailed, time.Time{}, "400"},
	} {
		t.Run(name, func(t *testing.T) {
			rg := changesRig(changesSource())
			rg.reply(status(tc.code))
			row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
			rg.tick(t)
			if row.status != tc.want || !strings.Contains(row.reason, tc.reason) || len(inserts(rg.db)) != 0 || row.Cursor != since0 {
				t.Errorf("row = %s %q cursor %q", row.status, row.reason, row.Cursor)
			}
			if !tc.due.IsZero() && !row.due.Equal(tc.due) {
				t.Errorf("due = %v, want %v", row.due, tc.due)
			}
		})
	}
}

func TestAChangesPassWaitsOutAShort429AndDefersOnALongOne(t *testing.T) {
	rg := changesRig(changesSource())
	calls := 0
	rg.reply(func(callRecord) (*pacing.Response, error) {
		calls++
		if calls == 1 {
			return throttled("2"), nil
		}
		return &pacing.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte(changesBody(false, "", "a@"+day2))}, nil
	})
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	if len(rg.slept) != 1 || rg.slept[0] != 2*time.Second || row.Cursor != day2 {
		t.Errorf("slept = %v, cursor = %q", rg.slept, row.Cursor)
	}

	long := changesRig(changesSource())
	long.reply(func(callRecord) (*pacing.Response, error) { return throttled("120"), nil })
	waiting := long.st.add(store.PhaseChanges, testTenant, "orders", since0)
	long.tick(t)
	if waiting.status != store.SyncDue || !waiting.due.Equal(t0.Add(120*time.Second)) || len(long.slept) != 0 {
		t.Errorf("row = %s due %v slept %v, want a deferral of the asked wait", waiting.status, waiting.due, long.slept)
	}
}

func TestAChangesStyleThatIsNotBuiltIsLoggedOnceAndFailsAClaimedRow(t *testing.T) {
	src := changesSource()
	src.Changes.Style = spec.ChangesEventList
	rg := changesRig(src)
	rg.tick(t)
	rg.tick(t)
	for _, call := range rg.st.scheduled {
		if call.phase == store.PhaseChanges {
			t.Errorf("a changes row was scheduled for a style that is not built: %+v", call)
		}
	}
	count := 0
	for _, e := range rg.logs.AllEntries() {
		if strings.Contains(e.Message, "event-list is not available in this server") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("logged %d times, want once", count)
	}
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	if row.status != store.SyncFailed || !strings.Contains(row.reason, "not available") {
		t.Errorf("row = %s %q", row.status, row.reason)
	}
}

func TestAChangesBlockThatWasRemovedFailsTheRow(t *testing.T) {
	rg := changesRig(listSource())
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	if row.status != store.SyncFailed || !strings.Contains(row.reason, "no longer declares changes") {
		t.Errorf("row = %s %q", row.status, row.reason)
	}
}

func TestOnlyTheLeaderRunsChangesAndSweeps(t *testing.T) {
	rg := changesRig(changesSource())
	rg.st.leader = false
	rg.st.done = []string{testTenant}
	row := rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	sweep := rg.st.add(store.PhaseSweep, testTenant, "orders", "")
	led, err := rg.r.Tick(context.Background())
	if led || err != nil || rg.st.claims != 0 || len(rg.st.scheduled) != 0 || len(rg.caller.calls) != 0 {
		t.Errorf("led = %v, err = %v, claims = %d, scheduled = %d, calls = %d", led, err, rg.st.claims, len(rg.st.scheduled), len(rg.caller.calls))
	}
	if row.status != store.SyncDue || sweep.status != store.SyncDue {
		t.Error("a replica that is not the leader must leave the rows alone")
	}
}

func TestChangesRunAtMostOncePerDayPerTenantAndModel(t *testing.T) {
	rg := changesRig(changesSource())
	rg.reply(pagesReply(changesBody(false, "", "a@"+day2)))
	rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.st.add(store.PhaseChanges, otherTenant, "orders", since0)
	rg.tick(t)
	rg.tick(t)
	if len(rg.caller.calls) != 2 {
		t.Fatalf("calls = %d, want one per tenant", len(rg.caller.calls))
	}
	rg.st.advance(23 * time.Hour)
	rg.tick(t)
	if len(rg.caller.calls) != 2 {
		t.Errorf("calls = %d after 23 hours, want 2", len(rg.caller.calls))
	}
	rg.st.advance(2 * time.Hour)
	rg.tick(t)
	if len(rg.caller.calls) != 4 {
		t.Errorf("calls = %d after a day, want a second run per tenant", len(rg.caller.calls))
	}
	if first := rg.caller.calls[2]; !strings.Contains(first.req.Path, "2026-12-02T00%3A00%3A00Z") {
		t.Errorf("the second run must start at the stored mark: %q", first.req.Path)
	}
}

func TestAFinishedFirstCopyGetsAChangesRowAndASweepRowOnce(t *testing.T) {
	rg := changesRig(changesSource())
	rg.st.done = []string{testTenant}
	rg.tick(t)
	rg.tick(t)
	if len(rg.st.rows) != 2 {
		t.Fatalf("rows = %d, want one changes and one sweep row", len(rg.st.rows))
	}
	for _, row := range rg.st.rows {
		switch row.Phase {
		case store.PhaseChanges:
			if !row.due.Equal(t0.Add(24*time.Hour)) || row.Cursor != "2026-12-11T10:00:00Z" {
				t.Errorf("changes row due %v cursor %q", row.due, row.Cursor)
			}
		case store.PhaseSweep:
			if !row.due.Equal(t0.Add(7*24*time.Hour)) || row.Cursor != "" {
				t.Errorf("sweep row due %v cursor %q", row.due, row.Cursor)
			}
		default:
			t.Errorf("unexpected phase %q", row.Phase)
		}
	}
}

func TestASingleObjectFirstCopyGetsASweepRow(t *testing.T) {
	src := changesSource()
	src.FirstCopy.Page = spec.PageSpec{Style: spec.PageSingle}
	rg := changesRig(src)
	rg.st.done = []string{testTenant}
	rg.tick(t)
	if len(rg.st.rows) != 2 {
		t.Fatalf("rows = %d, want one changes and one sweep row", len(rg.st.rows))
	}
	for _, row := range rg.st.rows {
		if row.Phase == store.PhaseSweep && (!row.due.Equal(t0.Add(7*24*time.Hour)) || row.Cursor != "") {
			t.Errorf("sweep row due %v cursor %q", row.due, row.Cursor)
		}
	}
}

func TestAnUnbuiltPageStyleGetsNoPeriodicRow(t *testing.T) {
	src := changesSource()
	src.FirstCopy.Page.Style = spec.PageIDCursor
	src.Changes.Page.Style = spec.PageLinkHeader
	rg := changesRig(src)
	rg.st.done = []string{testTenant}
	rg.tick(t)
	if len(rg.st.rows) != 0 || !logged(rg, "id-cursor is not available") || !logged(rg, "link-header is not available") {
		t.Errorf("rows = %d", len(rg.st.rows))
	}
}

func TestAPeriodicRowThatCannotBeScheduledIsLogged(t *testing.T) {
	rg := changesRig(changesSource())
	rg.st.scheduleErr = errors.New("down")
	rg.tick(t)
	found := false
	for _, e := range rg.logs.AllEntries() {
		found = found || (e.Data["status"] == "unrecorded" && e.Level == logrus.ErrorLevel && e.Data["integration"] == "acme")
	}
	if !found {
		t.Error("a failure to schedule must be logged")
	}
}

func TestAPeriodicClaimThatFailsEndsThePassUnlessCopiesWereClaimed(t *testing.T) {
	rg := changesRig(changesSource())
	rg.st.claimErr = errors.New("down")
	if _, err := rg.r.Tick(context.Background()); err == nil {
		t.Error("a failed claim with nothing else claimed must end the pass with the error")
	}

	logger, hook := logtest.NewNullLogger()
	fs := &fakeSync{now: t0, leader: true}
	row := fs.add("acme", testTenant, "orders", "")
	copies := newPhaseRig(copySet(map[string]spec.Source{"orders": listSource()}))
	copies.st.claimErr = errors.New("down")
	copies.caller.reply = pagesReply(listBody(false, "", "a"))
	runner := NewRunner(RunnerConfig{
		Store: fs, Phases: copies.st, DB: copies.db, Set: func() *spec.Set { return copySet(map[string]spec.Source{"orders": listSource()}) },
		Caller: copies.caller, Now: func() time.Time { return t0 }, Log: logrus.NewEntry(logger),
	})
	// The pass ends with the claim error on its next round; the copy claimed before it still ran.
	if _, err := runner.Tick(context.Background()); err == nil || row.status != store.SyncIdle {
		t.Errorf("err = %v, row = %s: a claimed copy still runs", err, row.status)
	}
	if len(hook.AllEntries()) == 0 || hook.AllEntries()[0].Level != logrus.ErrorLevel {
		t.Error("the failed periodic claim must be logged")
	}

	full := &fakePhases{now: t0, leader: true, seen: map[string]map[string]bool{}}
	fs2 := &fakeSync{now: t0, leader: true}
	fs2.add("acme", testTenant, "orders", "")
	limited := NewRunner(RunnerConfig{
		Store: fs2, Phases: full, DB: copies.db, Set: func() *spec.Set { return copySet(map[string]spec.Source{"orders": listSource()}) },
		Caller: copies.caller, Limit: 1, Now: func() time.Time { return t0 }, Log: logrus.NewEntry(logger),
	})
	if _, err := limited.Tick(context.Background()); err != nil || full.claims != 1 {
		t.Errorf("err = %v, periodic claims = %d: a full round claims no periodic run, only the empty last round does", err, full.claims)
	}
}

func TestChangesHelpers(t *testing.T) {
	// The first is 01:30 UTC on the 2nd, so it is later in time though it sorts first as text.
	if !later("2026-12-01T23:30:00-02:00", "2026-12-02T00:00:00Z") || later("2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z") {
		t.Error("two RFC 3339 times compare as times")
	}
	if !later("b", "a") || later("a", "b") || !later("x", "") {
		t.Error("anything else compares as text, and anything beats nothing")
	}
	items := []any{map[string]any{"at": "2026-12-03T00:00:00Z"}, map[string]any{"other": 1}, map[string]any{"at": nil}, map[string]any{"at": "2026-12-01T00:00:00Z"}}
	if got := highWater("", items, "at"); got != "2026-12-03T00:00:00Z" {
		t.Errorf("highWater = %q", got)
	}
	if got := highWater("2026-12-09T00:00:00Z", items, "at"); got != "2026-12-09T00:00:00Z" {
		t.Errorf("a mark ahead of every record stays: %q", got)
	}
	if got := fillSince(json.RawMessage("50"), "x"); string(got) != "50" {
		t.Errorf("a number is left alone: %s", got)
	}
	if got := fillSince(json.RawMessage(`"no token"`), "x"); string(got) != `"no token"` {
		t.Errorf("a string without the token is left alone: %s", got)
	}
}

func TestAPassThatCannotStoreItsOutcomeIsLogged(t *testing.T) {
	rg := changesRig(changesSource())
	rg.reply(pagesReply(changesBody(false, "", "a@"+day2)))
	rg.st.completeErr = errors.New("down")
	rg.st.add(store.PhaseChanges, testTenant, "orders", since0)
	rg.tick(t)
	found := false
	for _, e := range rg.logs.AllEntries() {
		found = found || (e.Data["status"] == "unrecorded" && e.Data["phase"] == store.PhaseChanges)
	}
	if !found {
		t.Error("an outcome that could not be stored must be logged")
	}
}
