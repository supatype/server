package gateway

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/supatype/server/internal/txwrite"
	"github.com/supatype/server/internal/utilities"
)

// POST /app-mcp/nested/{table}: write a parent record and its children in one transaction (phase 4,
// spec section 5.1). The MCP sends it only for a call that carries children; the gateway checks
// everything again, because the MCP is not trusted. The transaction path (internal/txwrite) runs it as
// the end user, so every row passes its own model's rules, as a REST write of that row would.

// appNestedPrefix is where a nested write to one exposed table is posted.
const appNestedPrefix = "/app-mcp/nested/"

func buildAppMCPNested(d *Deps) http.Handler { return d.appMCP().callerHandler(respondNested) }

func respondNested(w http.ResponseWriter, a *appMCP, caller appCaller, r *http.Request) {
	run := nestedRun{
		ex: a.writes(), restSchema: a.restSchema(r),
		identity: func(r *http.Request) (txwrite.Identity, error) { return a.bulkIdentity(r, caller) },
	}
	read := func() (*nestedCall, bool) {
		app, _ := a.app(r)
		call, ref := readNested(r, app, a.restSchema(r), chi.URLParam(r, "table"), caller.scopes)
		if ref != nil {
			writeAppRefusal(w, ref)
			return nil, false
		}
		return call, run.passes(w, call)
	}
	call, ok := read()
	if !ok {
		return
	}
	again := func() bool {
		if a.stillAdmitted(w, r) {
			call, ok = read()
			return ok
		}
		return false
	}
	ask := turnAsk{lane: a.line.transactions, visitor: visitor{sub: caller.sub}, wait: waitLeft(r), again: again}
	a.inTurn(w, r, ask, func(w http.ResponseWriter, r *http.Request) { run.run(w, r, call) })
}

// nestedRun is what both nested routes share once a call is read: where it runs and as whom. The
// identity is made last, after every check that needs no SQL, so a caller that cannot have one is told so
// only for a call that would have run.
type nestedRun struct {
	ex         *txwrite.Executor
	restSchema string
	identity   func(*http.Request) (txwrite.Identity, error)
}

// passes checks what of the call needs no SQL, answering with the first thing that refused it.
func (n nestedRun) passes(w http.ResponseWriter, call *nestedCall) bool {
	ref, txErr := call.check()
	if ref != nil {
		writeAppRefusal(w, ref)
		return false
	}
	if txErr != nil {
		writeTxError(w, txErr, true)
		return false
	}
	if err := n.ex.Available(); err != nil {
		writeTxError(w, err, true)
		return false
	}
	return true
}

// run runs a call that passed, answering with its rows or what refused it.
func (n nestedRun) run(w http.ResponseWriter, r *http.Request, call *nestedCall) {
	id, err := n.identity(r)
	if err != nil {
		writeMintFailure(w, err)
		return
	}
	runNested(r.Context(), w, n.ex, id, call, n.restSchema)
}

// runNested reads the call's tables, builds its plan and runs it, all under the one budget of the call.
func runNested(ctx context.Context, w http.ResponseWriter, ex *txwrite.Executor, id txwrite.Identity, call *nestedCall, restSchema string) {
	var built nestedPlan
	written, err := ex.RunWithColumns(ctx, id, call.tableList(restSchema), func(filled []txwrite.Table) (txwrite.Plan, error) {
		built = call.build(call.withColumns(filled))
		return built.plan, nil
	})
	if err != nil {
		writeTxError(w, err, true)
		return
	}
	utilities.WriteJSON(w, http.StatusOK, call.answer(built.roles, written))
}

// tableList is the parent's and each relation's table as bulk resolves one, parent first, with no
// columns yet.
func (c *nestedCall) tableList(restSchema string) []txwrite.Table {
	all := []txwrite.Table{bulkTable(c.parent, restSchema)}
	for _, r := range c.rels {
		all = append(all, bulkTable(r.model, restSchema))
	}
	return all
}

// withColumns pairs the tables of tableList, now with the columns of the catalog as it is now, with the
// parent and the relations they came from.
func (c *nestedCall) withColumns(filled []txwrite.Table) nestedTables {
	out := nestedTables{parent: filled[0], children: make(map[string]txwrite.Table, len(c.rels))}
	for i, r := range c.rels {
		out.children[r.name] = filled[i+1]
	}
	return out
}
