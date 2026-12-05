package gateway

import (
	"net/http"
	"testing"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// The route POST /app-mcp/nested/{table} (phase 4, session P3), up to the point where it would take a
// connection. Everything refused here is refused before any SQL, which the pool fails the test for.
// The checks and the plan themselves are in appmcp_nested_logic_test.go, and the rows' rules against a
// real database in internal/txwrite/live_nested_test.go.

func nestedManifest() *proxy.RouteManifest {
	return &proxy.RouteManifest{
		Schema:   "public",
		Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
		MCPApp:   nestedAppMCP(nil),
	}
}

func nestedRig(t *testing.T, ex *txwrite.Executor) *appRig {
	t.Helper()
	return newAppRigWith(t, nestedManifest(), withTx(ex))
}

func nestedPost(t *testing.T, a *appRig, table, body, scope string) (int, map[string]any) {
	t.Helper()
	token := signApp(t, appClaims(withScope(scope)))
	rec := a.do(http.MethodPost, "/app-mcp/nested/"+table, proven(token, testMCPKey, body))
	return rec.Code, bodyOf(rec.Body.Bytes())
}

func TestNestedRefusesBeforeAnySQL(t *testing.T) {
	a := nestedRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))
	up := `{"op":"update","key":{"id":` + pid + `},"children":{"fields":`
	for _, tc := range []struct {
		name, table, body, scope string
		status                   int
		code, path, column       string
		max                      float64
	}{
		{name: "a table that is not exposed", table: "secrets", body: up + `{"create":[{"name":"a"}]}}}`, status: 403, code: "not_exposed"},
		{name: "T17 a read only token", table: "interface", body: up + `{"create":[{"name":"a"}]}}}`, scope: "mcp:read", status: 403, code: "insufficient_scope"},
		{name: "T12 a relation over its max", table: "interface", body: `{"op":"create","children":{"fields":{"create":` + fieldRows(6) + `}}}`,
			status: 400, code: "too_many", path: "fields", max: 5},
		{name: "T13 one child key in update and delete", table: "interface", body: up + `{"update":[{"id":"a","name":"x"}],"delete":[{"id":"a"}]}}}`,
			status: 400, code: "duplicate_key", path: "fields.delete[0]"},
		{name: "a foreign key sent by a child", table: "interface", body: `{"op":"create","children":{"fields":{"create":[{"interface_id":` + pid + `}]}}}`,
			status: 400, code: "not_exposed", column: "interface_id"},
		{name: "a field that is not exposed", table: "interface", body: `{"op":"create","record":{"secret":1},"children":{"fields":{"create":[{"name":"a"}]}}}`,
			status: 400, code: "not_exposed", column: "secret"},
		{name: "a body that is not json", table: "interface", body: `[`, status: 400, code: "invalid_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := tc.scope
			if scope == "" {
				scope = rw
			}
			status, body := nestedPost(t, a, tc.table, tc.body, scope)
			if status != tc.status || body["error"] != tc.code {
				t.Fatalf("answer %d %v, want %d %s", status, body, tc.status, tc.code)
			}
			if tc.path != "" && body["path"] != tc.path {
				t.Errorf("path = %v, want %s", body["path"], tc.path)
			}
			if tc.max != 0 && body["max"] != tc.max {
				t.Errorf("max = %v, want %v", body["max"], tc.max)
			}
			if tc.column != "" && body["column"] != tc.column {
				t.Errorf("column = %v, want %s", body["column"], tc.column)
			}
		})
	}
}

// T15: a drafts model on either side is refused by the route, even from a manifest that carries children for it.
func TestNestedRefusesAModelThatKeepsDrafts(t *testing.T) {
	for name, mutate := range map[string]func(p, c *proxy.AppMCPModel){
		"the parent": func(p, _ *proxy.AppMCPModel) { p.Drafts = true },
		"the child":  func(_, c *proxy.AppMCPModel) { c.Drafts = true },
	} {
		m := nestedManifest()
		m.MCPApp = nestedAppMCP(mutate)
		a := newAppRigWith(t, m, withTx(txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
		status, body := nestedPost(t, a, "interface", `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, rw)
		if status != 400 || body["error"] != "not_exposed" {
			t.Errorf("drafts on %s: %d %v, want 400 not_exposed", name, status, body)
		}
	}
}

// A switched-off operation takes the nested route away for it, as it does the tools.
func TestNestedFollowsTheRuntimeSwitch(t *testing.T) {
	for model, op := range map[string]string{"Interface": "create", "InterfaceField": "create"} {
		m := nestedManifest()
		m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{model: {Operations: []string{op}}}
		a := newAppRigWith(t, m, withTx(txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
		status, body := nestedPost(t, a, "interface", `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, rw)
		if body["error"] != "not_exposed" || (status != 403 && status != 400) {
			t.Errorf("with %s %s off: %d %v, want not_exposed", model, op, status, body)
		}
	}
}

func TestNestedAnswers503WhenThereIsNoTransactionPath(t *testing.T) {
	a := nestedRig(t, txwrite.New(txwrite.Config{}))
	status, body := nestedPost(t, a, "interface", `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, rw)
	if status != http.StatusServiceUnavailable || body["error"] != txwrite.CodeUnavailable || body["path"] != "" {
		t.Fatalf("answer %d %v, want 503 tx_path_unavailable with an empty path", status, body)
	}
}

func TestNestedNeedsTheMCPsProofAndTheAppToBeOn(t *testing.T) {
	a := nestedRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))
	token := signApp(t, appClaims())
	if rec := a.do(http.MethodPost, "/app-mcp/nested/interface", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	}); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Errorf("no proof: %d, want a refusal", rec.Code)
	}
	if rec := a.do(http.MethodGet, "/app-mcp/nested/interface", proven(token, testMCPKey, "")); rec.Code == http.StatusOK {
		t.Errorf("GET on the nested route was answered")
	}
	off := newAppRigWith(t, &proxy.RouteManifest{Schema: "public"}, withTx(txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
	status, body := nestedPost(t, off, "interface", `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, rw)
	if status != http.StatusNotFound || body["error"] != "app_mcp_off" {
		t.Errorf("app off: %d %v, want 404 app_mcp_off", status, body)
	}
}

func TestTheGuardAdmitsOnlyANestedRouteOfOneTable(t *testing.T) {
	for path, want := range map[string]bool{
		"/app-mcp/nested/interface":  true,
		"/app-mcp/nested/":           false,
		"/app-mcp/nested":            false,
		"/app-mcp/nested/a/b":        false,
		"/app-mcp/nested/../x":       false,
		"/app-mcp/nested/task.v2":    false,
		"/app-mcp/nestedx/interface": false,
	} {
		if got := isAppMCPRoute(http.MethodPost, path); got != want {
			t.Errorf("isAppMCPRoute(POST %q) = %v, want %v", path, got, want)
		}
	}
	if isAppMCPRoute(http.MethodGet, "/app-mcp/nested/interface") {
		t.Error("a GET is not a nested write")
	}
}

// T16, server side: /app-mcp/models tells the MCP about children only where a nested call can run.
func TestModelsReportChildrenOnlyWhereANestedCallRuns(t *testing.T) {
	children := func(a *appRig) int {
		token := signApp(t, appClaims())
		rec := a.do(http.MethodGet, "/app-mcp/models", proven(token, testMCPKey, ""))
		models, _ := bodyOf(rec.Body.Bytes())["models"].([]any)
		for _, m := range models {
			if model, _ := m.(map[string]any); model["model"] == "Interface" {
				kids, _ := model["children"].([]any)
				return len(kids)
			}
		}
		t.Fatal("the Interface model is not in the answer")
		return 0
	}
	if n := children(nestedRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))); n != 1 {
		t.Errorf("with a transaction path: %d children, want 1", n)
	}
	if n := children(nestedRig(t, txwrite.New(txwrite.Config{}))); n != 0 {
		t.Errorf("without a transaction path: %d children, want none", n)
	}
}

// A caller whose token is not an end user's cannot have one minted for it, so the call is refused
// before any SQL, as a bulk call is.
func TestNestedRefusesACallerThatCannotBeMintedFor(t *testing.T) {
	a := nestedRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))
	token := signApp(t, appClaims(withScope(rw), withClaim("role", "service_role")))
	rec := a.do(http.MethodPost, "/app-mcp/nested/interface", proven(token, testMCPKey,
		`{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`))
	if rec.Code != http.StatusForbidden {
		t.Errorf("another role: %d %s, want 403", rec.Code, rec.Body)
	}
}
