package sync

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// refetchedIDs are the ids the sweep asked the service about, in order.
func refetchedIDs(rg *phaseRig) []string {
	var ids []string
	for _, c := range rg.caller.calls {
		if id := c.vars[spec.VarID]; id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func parentDeletes(rg *phaseRig) []string {
	var ids []string
	for _, d := range deletes(rg.db) {
		if strings.Contains(d.sql, `"workspace"."orders"`) {
			ids = append(ids, d.args[1].(string))
		}
	}
	return ids
}

// A row missing from the listing is deleted only when the refetch says it is gone.
func TestASweepDeletesAMissingRowOnlyAfterTheServiceSaysItIsGone(t *testing.T) {
	rg, row := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), status(http.StatusNotFound)))
	rg.tick(t)
	if got := refetchedIDs(rg); len(got) != 1 || got[0] != "b" {
		t.Errorf("refetched = %v, want only the row the listing did not show", got)
	}
	if got := parentDeletes(rg); len(got) != 1 || got[0] != "b" {
		t.Errorf("deleted = %v, want b", got)
	}
	if row.status != store.SyncDue || row.reason != "" {
		t.Errorf("row = %s %q", row.status, row.reason)
	}
	for _, c := range rg.caller.calls {
		if c.vars[spec.VarID] != "" && (c.integration != "acme" || c.tenant != testTenant) {
			t.Errorf("the refetch must go through the tenant's own connection: %+v", c)
		}
	}
}

// A row the listing missed but the refetch shows is saved again, never deleted.
func TestASweepAppliesARowTheRefetchShowsStillExists(t *testing.T) {
	rg, _ := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), func(c callRecord) (*pacing.Response, error) {
		return jsonReply(http.StatusOK, orderRefetchBody(c.vars[spec.VarID]))(c)
	}))
	rg.tick(t)
	if got := parentDeletes(rg); len(got) != 0 {
		t.Fatalf("a row that still exists was deleted: %v", got)
	}
	ins := inserts(rg.db)
	if len(ins) != 1 || ins[0].args[0] != testTenant || ins[0].args[1] != "b" {
		t.Fatalf("inserts = %+v, want one upsert of b for the tenant", ins)
	}
	if rg.db.commits != 1 {
		t.Errorf("commits = %d", rg.db.commits)
	}
}

// A refetch that fails keeps its row, is logged without the id, and does not stop the others.
func TestASweepKeepsARowWhoseRefetchFailsAndLogsIt(t *testing.T) {
	for name, fail := range map[string]func(callRecord) (*pacing.Response, error){
		"server fault": status(http.StatusInternalServerError),
		"throttled":    func(callRecord) (*pacing.Response, error) { return throttled("1"), nil },
		"not reached":  func(callRecord) (*pacing.Response, error) { return nil, errors.New("connection refused") },
		"not a record": jsonReply(http.StatusOK, `{"data":{}}`),
	} {
		t.Run(name, func(t *testing.T) {
			rg, row := sweepRig(sweepSource())
			rg.db.query = localIDsFrom("a", "b", "c")
			rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), func(c callRecord) (*pacing.Response, error) {
				if c.vars[spec.VarID] == "b" {
					return fail(c)
				}
				return status(http.StatusNotFound)(c)
			}))
			rg.tick(t)
			if got := parentDeletes(rg); len(got) != 1 || got[0] != "c" {
				t.Errorf("deleted = %v, want only c: b could not be confirmed", got)
			}
			if row.status != store.SyncDue || row.reason != "" || !row.due.Equal(t0.Add(7*24*time.Hour)) {
				t.Errorf("row = %s %q, want the sweep to finish and wait a week", row.status, row.reason)
			}
			if !logged(rg, "could not be confirmed with the service") {
				t.Error("the failed refetch was not logged")
			}
			for _, e := range rg.logs.AllEntries() {
				if strings.Contains(e.Message, "could not be confirmed") {
					for _, v := range e.Data {
						if v == "b" {
							t.Errorf("the log carries the row's id: %v", e.Data)
						}
					}
				}
			}
		})
	}
}

func TestASweepDeletesNothingWhenEveryRefetchFails(t *testing.T) {
	rg, _ := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), status(http.StatusBadGateway)))
	rg.tick(t)
	if len(deletes(rg.db)) != 0 || rg.db.commits != 0 {
		t.Errorf("deletes = %v, commits = %d", deletes(rg.db), rg.db.commits)
	}
}

// A model with no refetch declared cannot be confirmed, so the sweep deletes nothing for it.
func TestASweepOfAModelWithNoRefetchDeletesNothing(t *testing.T) {
	src := sweepSource()
	src.Refetch = nil
	rg, row := sweepRig(src)
	rg.db.query = localIDsFrom("a", "b")
	rg.reply(pagesReply(listBody(false, "", "a")))
	rg.tick(t)
	if len(deletes(rg.db)) != 0 {
		t.Errorf("deletes = %v", deletes(rg.db))
	}
	if row.status != store.SyncDue || !logged(rg, "could not be confirmed") {
		t.Errorf("row = %s, logged = %v", row.status, logged(rg, "could not be confirmed"))
	}
}

// Decision 33: a listing that returned no ids deletes nothing and asks the service about nothing.
func TestASweepWhoseListingHasNoIdsDeletesNothingAndRefetchesNothing(t *testing.T) {
	rg, _ := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b", "c")
	rg.reply(sweepReply(pagesReply(listBody(false, "")), status(http.StatusNotFound)))
	rg.tick(t)
	if len(deletes(rg.db)) != 0 || len(refetchedIDs(rg)) != 0 || rg.db.begun != 0 {
		t.Errorf("deletes = %v, refetched = %v, begun = %d", deletes(rg.db), refetchedIDs(rg), rg.db.begun)
	}
}

// A mix in one batch: gone is deleted, still there is saved, failed is kept.
func TestASweepSettlesEachMissingRowByItsOwnAnswer(t *testing.T) {
	rg, _ := sweepRig(sweepSource())
	rg.db.query = localIDsFrom("a", "b", "c", "d")
	rg.reply(sweepReply(pagesReply(listBody(false, "", "a")), func(c callRecord) (*pacing.Response, error) {
		switch c.vars[spec.VarID] {
		case "b":
			return jsonReply(http.StatusOK, orderRefetchBody("b"))(c)
		case "c":
			return status(http.StatusGone)(c)
		}
		return status(http.StatusInternalServerError)(c)
	}))
	rg.tick(t)
	if got := parentDeletes(rg); len(got) != 1 || got[0] != "c" {
		t.Errorf("deleted = %v, want c", got)
	}
	if ins := inserts(rg.db); len(ins) != 1 || ins[0].args[1] != "b" {
		t.Errorf("inserts = %+v, want b saved", ins)
	}
}
