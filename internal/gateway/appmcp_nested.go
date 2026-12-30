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
	app, _ := a.app(r)
	call, ref := readNested(r, app, a.restSchema(r), chi.URLParam(r, "table"), caller.scopes)
	if ref != nil {
		writeAppRefusal(w, ref)
		return
	}
	run := nestedRun{
		ex: a.writes(), restSchema: a.restSchema(r),
		identity: func() (txwrite.Identity, error) { return a.bulkIdentity(r, caller) },
		turn:     func() (*laneTurn, bool) { return a.takeTurn(w, r, a.line.transactions, caller.sub) },
	}
	run.serve(w, r, call)
}

// nestedRun is what both nested routes share once a call is read: where it runs and as whom. The
// identity is made last, after every check that needs no SQL, so a caller that cannot have one is told so
// only for a call that would have run.
type nestedRun struct {
	ex         *txwrite.Executor
	restSchema string
	identity   func() (txwrite.Identity, error)
	// turn waits for the call's turn in the app MCP's line, answering for itself when there is none. Nil for
	// a user's own nested write, which is normal API traffic and never waits there.
	turn func() (*laneTurn, bool)
}

// serve checks the call and runs it, answering with the call's rows or the first thing that refused it.
func (n nestedRun) serve(w http.ResponseWriter, r *http.Request, call *nestedCall) {
	ref, txErr := call.check()
	if ref != nil {
		writeAppRefusal(w, ref)
		return
	}
	if txErr != nil {
		writeTxError(w, txErr, true)
		return
	}
	if err := n.ex.Available(); err != nil {
		writeTxError(w, err, true)
		return
	}
	if n.turn != nil {
		turn, ok := n.turn()
		if !ok {
			return
		}
		defer turn.leave()
	}
	id, err := n.identity()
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
