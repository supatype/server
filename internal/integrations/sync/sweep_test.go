package sync

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// sweepSource is an order model with a child table, listed by its first copy.
func sweepSource() spec.Source {
	src := listSource()
	src.Children = orderSource().Children
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/orders/{id}"}, At: "data.order"}
	return src
}

// sweepReply answers the listing from list and every refetch from refetch. A refetch is told apart
// by the id it carries.
func sweepReply(list, refetch func(callRecord) (*pacing.Response, error)) func(callRecord) (*pacing.Response, error) {
	return func(c callRecord) (*pacing.Response, error) {
		if c.vars[spec.VarID] != "" {
			return refetch(c)
		}
		return list(c)
	}
}

// orderRefetchBody is the answer to a refetch of an order that still exists.
func orderRefetchBody(id string) string {
	return fmt.Sprintf(`{"data":{"order":{"id":%q,"updated_at":"2026-12-01T00:00:00Z","total":7,"status":"open"}}}`, id)
}

func sweepRig(src spec.Source) (*phaseRig, *phaseRow) {
	rg := changesRig(src)
	return rg, rg.st.add(store.PhaseSweep, testTenant, "orders", "")
}

func TestASweepDeletesALocalRowTheServiceNoLongerHoldsChildrenFirst(t *testing.T) {
	rg, row := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b", "c")
	rg.reply(sweepReply(pagesReply(listBody(true, "c1", "a"), listBody(false, "", "b")), status(http.StatusNotFound)))
	rg.tick(t)
	del := deletes(rg.db)
	if len(del) != 2 {
		t.Fatalf("deletes = %+v, want the child rows of c and then c", del)
	}
	if !strings.Contains(del[0].sql, `"workspace"."order_items"`) || del[0].args[0] != "c" || del[0].args[1] != testTenant {
		t.Errorf("first delete = %s %v, want the children of c", del[0].sql, del[0].args)
	}
	if !strings.Contains(del[1].sql, `"workspace"."orders"`) || del[1].args[0] != testTenant || del[1].args[1] != "c" {
		t.Errorf("second delete = %s %v, want the parent c of this tenant", del[1].sql, del[1].args)
	}
	if row.status != store.SyncDue || !row.due.Equal(t0.Add(7*24*time.Hour)) || row.Cursor != "" || row.reason != "" {
		t.Errorf("row = %s due %v", row.status, row.due)
	}
	if len(rg.st.cleared) != 1 || rg.st.cleared[0] != "run-1" || rg.st.touches != 1 || rg.db.commits != 1 {
		t.Errorf("cleared = %v, touches = %d, commits = %d", rg.st.cleared, rg.st.touches, rg.db.commits)
	}
	if rg.db.writes()[0].args[2] != testTenant {
		t.Errorf("the id listing must be scoped to the tenant: %v", rg.db.writes()[0].args)
	}
	found := false
	for _, e := range rg.logs.AllEntries() {
		found = found || (e.Data["phase"] == store.PhaseSweep && e.Data["rows"] == 1 && e.Data["pages"] == 2 && e.Data["status"] == "done")
	}
	if !found {
		t.Error("the sweep's pages, rows and status must be logged")
	}
}

func TestASweepThatDidNotFinishEveryPageDeletesNothing(t *testing.T) {
	stuck := listBody(true, "", "a")
	noID := `{"data":{"orders":{"nodes":[{"total":1}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`
	for name, tc := range map[string]struct {
		second string
		code   int
		want   string
	}{
		"server fault":   {code: http.StatusBadGateway, want: store.SyncDue},
		"refused key":    {code: http.StatusUnauthorized, want: store.SyncDue},
		"final answer":   {code: http.StatusBadRequest, want: store.SyncFailed},
		"cursor stuck":   {second: stuck, want: store.SyncFailed},
		"record no id":   {second: noID, want: store.SyncFailed},
		"not a JSON doc": {second: "nope", want: store.SyncFailed},
	} {
		t.Run(name, func(t *testing.T) {
			rg, row := sweepRig(sweepSource())
			rg.db.query = localIDsFrom("a", "b", "c")
			calls := 0
			rg.reply(func(callRecord) (*pacing.Response, error) {
				calls++
				if calls == 1 {
					return &pacing.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte(listBody(true, "c1", "a"))}, nil
				}
				if tc.second != "" {
					return &pacing.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte(tc.second)}, nil
				}
				return &pacing.Response{Status: tc.code, Header: http.Header{}}, nil
			})
			rg.tick(t)
			if rg.db.begun != 0 || len(deletes(rg.db)) != 0 {
				t.Fatalf("an unfinished sweep touched the tables: begun %d, deletes %v", rg.db.begun, deletes(rg.db))
			}
			if row.status != tc.want || row.reason == "" {
				t.Errorf("row = %s %q", row.status, row.reason)
			}
			if len(rg.st.cleared) != 1 {
				t.Errorf("the seen ids must be cleared after a failed run: %v", rg.st.cleared)
			}
		})
	}
}

func TestASweepOfAnEmptyListDeletesNothing(t *testing.T) {
	rg, row := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(pagesReply(listBody(false, "")))
	rg.tick(t)
	if rg.db.begun != 0 || row.status != store.SyncDue || !row.due.Equal(t0.Add(7*24*time.Hour)) {
		t.Errorf("begun = %d, row = %s due %v", rg.db.begun, row.status, row.due)
	}
	if len(rg.caller.calls) != 1 || len(deletes(rg.db)) != 0 {
		t.Errorf("an empty listing must delete nothing and ask the service about nothing: calls %d, deletes %v", len(rg.caller.calls), deletes(rg.db))
	}
}

func TestASweepWorksThroughALargeTableInBatches(t *testing.T) {
	var local, seen []string
	for i := 1; i <= 2*sweepBatch; i++ {
		id := fmt.Sprintf("id%04d", i)
		local = append(local, id)
		if id != "id0777" && id != "id1400" {
			seen = append(seen, id)
		}
	}
	rg, _ := sweepRig(sweepSource())
	rg.db.query = localIDsFrom(local...)
	rg.reply(sweepReply(pagesReply(listBody(false, "", seen...)), status(http.StatusNotFound)))
	rg.tick(t)
	var parents []string
	for _, d := range deletes(rg.db) {
		if strings.Contains(d.sql, `"workspace"."orders"`) {
			parents = append(parents, d.args[1].(string))
		}
	}
	// Three batches are read, and the two that hold a gone row are written.
	if rg.db.begun != 5 || len(parents) != 2 || parents[0] != "id0777" || parents[1] != "id1400" {
		t.Errorf("begun = %d, parents deleted = %v, want 5 transactions and id0777, id1400", rg.db.begun, parents)
	}
	var lists []stmt
	for _, s := range rg.db.writes() {
		if strings.HasPrefix(s.sql, "SELECT") {
			lists = append(lists, s)
		}
	}
	if len(lists) != 3 || lists[0].args[0] != "" || lists[1].args[0] != "id1000" || lists[2].args[0] != "id2000" {
		t.Errorf("each batch must start after the last id of the one before: %v", lists)
	}
}

func TestASweepOfAModelWithoutATenantColumnListsAndDeletesByIdOnly(t *testing.T) {
	src := sweepSource()
	src.Children = nil
	src.Columns.Tenant = ""
	rg, _ := sweepRig(src)
	rg.db.query = localIDsFrom("a", "z")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), status(http.StatusNotFound)))
	rg.tick(t)
	list := rg.db.writes()[0]
	del := deletes(rg.db)
	if strings.Contains(list.sql, "$3") || len(list.args) != 2 || len(del) != 1 || len(del[0].args) != 1 || del[0].args[0] != "z" {
		t.Errorf("list = %s %v, deletes = %v", list.sql, list.args, del)
	}
}

func TestASweepThatFailsInTheDatabaseIsRetriedOrFailedByItsCause(t *testing.T) {
	cases := map[string]struct {
		setup func(rg *phaseRig)
		want  string
	}{
		"begin":   {func(rg *phaseRig) { rg.db.beginErr = errors.New("down") }, store.SyncDue},
		"role":    {func(rg *phaseRig) { rg.db.roleErr = errors.New("down") }, store.SyncDue},
		"list":    {func(rg *phaseRig) { rg.db.query = func(stmt) ([]string, error) { return nil, errors.New("down") } }, store.SyncDue},
		"scan":    {func(rg *phaseRig) { rg.db.scanErr = errors.New("bad") }, store.SyncDue},
		"rows":    {func(rg *phaseRig) { rg.db.rowsErr = errors.New("cut off") }, store.SyncDue},
		"unseen":  {func(rg *phaseRig) { rg.st.unseenErr = errors.New("down") }, store.SyncDue},
		"commit":  {func(rg *phaseRig) { rg.db.commit = errors.New("down") }, store.SyncDue},
		"start":   {func(rg *phaseRig) { rg.st.startErr = errors.New("down") }, store.SyncDue},
		"record":  {func(rg *phaseRig) { rg.st.addErr = errors.New("down") }, store.SyncDue},
		"delete":  {func(rg *phaseRig) { rg.db.exec = failingDelete(errors.New("down")) }, store.SyncDue},
		"foreign": {func(rg *phaseRig) { rg.db.exec = failingDelete(&pgconn.PgError{Code: "23503", Message: "in use"}) }, store.SyncFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rg, row := sweepRig(sweepSource())
			rg.db.query = localIDsFrom("a", "c")
			tc.setup(rg)
			rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), status(http.StatusNotFound)))
			rg.tick(t)
			if row.status != tc.want || row.reason == "" {
				t.Errorf("row = %s %q, want %s with a reason", row.status, row.reason, tc.want)
			}
		})
	}
}

func failingDelete(err error) func(stmt) (int64, error) {
	return func(s stmt) (int64, error) {
		if strings.HasPrefix(s.sql, "DELETE FROM") {
			return 0, err
		}
		return 1, nil
	}
}

func TestASweepThatCannotClearItsSeenIdsStillEndsAndSaysSo(t *testing.T) {
	rg, row := sweepRig(sweepSource())
	rg.st.clearErr = errors.New("down")
	rg.reply(pagesReply(listBody(false, "", "a")))
	rg.tick(t)
	if row.status != store.SyncDue || row.reason != "" || !logged(rg, "seen ids could not be cleared") {
		t.Errorf("row = %s %q", row.status, row.reason)
	}
}

func TestSweepsRunAtMostOncePerWeekPerTenantAndModel(t *testing.T) {
	rg, _ := sweepRig(sweepSource())
	rg.st.add(store.PhaseSweep, otherTenant, "orders", "")
	rg.reply(pagesReply(listBody(false, "", "a")))
	rg.tick(t)
	rg.tick(t)
	if len(rg.caller.calls) != 2 {
		t.Fatalf("calls = %d, want one per tenant", len(rg.caller.calls))
	}
	rg.st.advance(6 * 24 * time.Hour)
	rg.tick(t)
	if len(rg.caller.calls) != 2 {
		t.Errorf("calls = %d after six days, want 2", len(rg.caller.calls))
	}
	rg.st.advance(25 * time.Hour)
	rg.tick(t)
	if len(rg.caller.calls) != 4 {
		t.Errorf("calls = %d after a week, want a second sweep per tenant", len(rg.caller.calls))
	}
}

func TestASweepOfAModelThatLostItsListFailsTheRow(t *testing.T) {
	gone := sweepSource()
	gone.FirstCopy = nil
	for name, set := range map[string]*phaseRig{
		"no first copy": changesRig(gone),
		"no model":      newPhaseRig(copySet(map[string]spec.Source{"carts": listSource()})),
	} {
		row := set.st.add(store.PhaseSweep, testTenant, "orders", "")
		set.tick(t)
		if row.status != store.SyncFailed || !strings.Contains(row.reason, "no longer declares") {
			t.Errorf("%s: row = %s %q", name, row.status, row.reason)
		}
	}
}

func TestASweepKeepsARowTheServiceStillHoldsAndAsksOnlyForItsOwnTenant(t *testing.T) {
	rg, _ := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a")
	rg.reply(pagesReply(listBody(false, "", "a")))
	rg.tick(t)
	if len(rg.caller.calls) != 1 || rg.caller.calls[0].tenant != testTenant {
		t.Errorf("calls = %+v", rg.caller.calls)
	}
	if len(deletes(rg.db)) != 0 {
		t.Errorf("a row the service still holds must stay: %v", deletes(rg.db))
	}
}
