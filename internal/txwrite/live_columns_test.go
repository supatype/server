package txwrite

import (
	"context"
	"net/http"
	"testing"
)

// WithColumns is how the gateway gets the columns of a nested write's tables before it builds the plan:
// the catalog as it is now, as the caller, and a plan built on them runs.
func TestLiveWithColumnsReadsTheCatalogAndThePlanRuns(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	bare := func(t Table) Table { t.Columns = nil; return t }
	ex := l.executor(l.pool(2))
	tables, err := ex.WithColumns(context.Background(), l.identity(alice), bare(parent), bare(child))
	if err != nil {
		t.Fatal(err)
	}
	if tables[0].Columns["owner"] != "uuid" || tables[1].Columns["iface_id"] != "uuid" || tables[1].Columns["name"] != "text" {
		t.Errorf("columns = %v and %v", tables[0].Columns, tables[1].Columns)
	}
	if written, err := ex.Run(context.Background(), l.identity(alice), createPlan(tables[0], tables[1], "Invoice", "a", "b")); err != nil || len(written) != 3 {
		t.Fatalf("a plan on the read columns: %v, %d rows, want 3", err, len(written))
	}
	given, err := ex.WithColumns(context.Background(), l.identity(alice), parent)
	if err != nil || len(given[0].Columns) != len(parent.Columns) {
		t.Errorf("a table that has its columns is left alone: %v %v", given, err)
	}
}

func TestLiveWithColumnsRefusesATableThatIsNotThere(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	_, err := ex.WithColumns(context.Background(), l.identity(alice), Table{Schema: l.schema, Name: "missing"})
	wantAnswer(t, err, http.StatusBadRequest, CodeInvalidInput, "")
	if _, err := ex.WithColumns(context.Background(), l.identity(alice)); err == nil {
		t.Error("no tables was accepted")
	}
}
