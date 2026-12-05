package txwrite

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// RunWithColumns is how the gateway gets the columns of a nested write's tables before it builds the plan:
// the catalog as it is now, as the caller, all in one query, and a plan built on them runs.
func TestLiveRunWithColumnsReadsTheCatalogAndThePlanRuns(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	bare := func(t Table) Table { t.Columns = nil; return t }
	ex := l.executor(l.pool(2))
	var tables []Table
	build := func(filled []Table) (Plan, error) {
		tables = filled
		return createPlan(filled[0], filled[1], "Invoice", "a", "b"), nil
	}
	written, err := ex.RunWithColumns(context.Background(), l.identity(alice), []Table{bare(parent), bare(child)}, build)
	if err != nil || len(written) != 3 {
		t.Fatalf("a plan on the read columns: %v, %d rows, want 3", err, len(written))
	}
	if tables[0].Columns["owner"] != "uuid" || tables[1].Columns["iface_id"] != "uuid" || tables[1].Columns["name"] != "text" {
		t.Errorf("columns = %v and %v", tables[0].Columns, tables[1].Columns)
	}
	if _, err := ex.RunWithColumns(context.Background(), l.identity(alice), []Table{parent, bare(child)}, build); err != nil || len(tables[0].Columns) != len(parent.Columns) {
		t.Errorf("a table that has its columns is left alone: %v %v", tables[0].Columns, err)
	}
}

func TestLiveRunWithColumnsRefusesATableThatIsNotThere(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	never := func([]Table) (Plan, error) {
		t.Fatal("a plan was built on a table that is not there")
		return Plan{}, nil
	}
	_, err := ex.RunWithColumns(context.Background(), l.identity(alice), []Table{{Schema: l.schema, Name: "missing"}}, never)
	wantAnswer(t, err, http.StatusBadRequest, CodeInvalidInput, "")
	if _, err := ex.RunWithColumns(context.Background(), l.identity(alice), nil, never); err == nil {
		t.Error("no tables was accepted")
	}
}

// One call is one budget: the catalog read and the write share Budget.Total, so a nested call cannot
// take twice as long as the budget before it answers.
func TestLiveRunWithColumnsSharesOneBudgetAcrossTheReadAndTheWrite(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	bare := func(t Table) Table { t.Columns = nil; return t }
	ex := l.executor(l.pool(2), func(c *Config) { c.Budget.Total = 300 * time.Millisecond })
	build := func(delay time.Duration) func([]Table) (Plan, error) {
		return func(tables []Table) (Plan, error) {
			time.Sleep(delay) // the plan takes this long to build, after the catalog read has used its share
			return createPlan(tables[0], tables[1], "Invoice", "a"), nil
		}
	}
	tables := []Table{bare(parent), bare(child)}
	if _, err := ex.RunWithColumns(context.Background(), l.identity(alice), tables, build(0)); err != nil {
		t.Fatalf("a call inside its budget: %v", err)
	}
	_, err := ex.RunWithColumns(context.Background(), l.identity(alice), tables, build(400*time.Millisecond))
	wantAnswer(t, err, http.StatusGatewayTimeout, CodeTimeout, "")
}
