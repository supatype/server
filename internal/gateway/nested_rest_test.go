package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// The route POST /nested/v1/{table}, up to the point where it would take a connection. Everything refused
// here is refused before any SQL, which the pool fails the test for. The checks and the plan are the ones
// of the app MCP's nested route, tested in appmcp_nested_logic_test.go; the rows' rules against a real
// database are in nested_rest_live_test.go.

// nestedModels is a project with an interface and its fields, the case the route is for, in the shape of
// the route manifest's models map. mutate changes the two models before the map is made.
func nestedModels(mutate func(parent, child *proxy.ModelMeta)) map[string]proxy.ModelMeta {
	parent := proxy.ModelMeta{
		Table: "interface", Fields: []proxy.ModelField{{Name: "id", Type: "uuid"}, {Name: "name", Type: "text"}},
		Children: []proxy.AppMCPChild{{
			Field: "fields", Table: "interface_field", Schema: "public", ForeignKey: []string{"interface_id"},
			References: []string{"id"}, Ops: []string{"create", "update", "delete"}, Max: 5,
		}},
	}
	child := proxy.ModelMeta{
		Table:  "interface_field",
		Fields: []proxy.ModelField{{Name: "id", Type: "uuid"}, {Name: "interface_id", Type: "uuid"}, {Name: "name", Type: "text"}},
	}
	if mutate != nil {
		mutate(&parent, &child)
	}
	return map[string]proxy.ModelMeta{"Interface": parent, "InterfaceField": child}
}

func nestedAPIRig(t *testing.T, ex *txwrite.Executor, mutate func(parent, child *proxy.ModelMeta)) *appRig {
	t.Helper()
	m := &proxy.RouteManifest{
		Schema:   "public",
		Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
		Models:   nestedModels(mutate),
	}
	return newAppRigWith(t, m, withTx(ex))
}

// userToken is a project user's token, as the auth service issues one: no MCP audience, no MCP scope.
func userToken(t *testing.T, mutate ...func(jwt.MapClaims)) string {
	t.Helper()
	claims := jwt.MapClaims{"sub": "user-1", "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}
	for _, m := range mutate {
		m(claims)
	}
	return signApp(t, claims)
}

// forged is a user's token signed with a key that is not the project's.
func forged(t *testing.T) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "user-1", "role": "authenticated"}).SignedString([]byte("not-the-project-key"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// nestedAPIPost posts body to /nested/v1/table as bearer, with the project's key in the apikey header
// as a client sends it.
func nestedAPIPost(t *testing.T, a *appRig, table, bearer, body string) (int, map[string]any) {
	t.Helper()
	rec := a.do(http.MethodPost, nestedAPIPrefix+table, func(r *http.Request) {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("apikey", signApp(t, jwt.MapClaims{"role": "anon"}))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		r.Body = io.NopCloser(strings.NewReader(body))
	})
	return rec.Code, bodyOf(rec.Body.Bytes())
}

const createFields = `{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"a"}]}}}`

// An anon or service_role caller, or none, is refused before anything is read: the data pool can only
// become authenticated, so there is no one to write as.
func TestNestedAPIRefusesACallerWhoIsNotSignedIn(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}), nil)
	for name, tc := range map[string]struct {
		bearer string
		status int
		code   string
	}{
		"no token":     {"", 401, "sign_in_required"},
		"the anon key": {signApp(t, jwt.MapClaims{"role": "anon"}), 401, "sign_in_required"},
		"service role": {signApp(t, jwt.MapClaims{"role": "service_role", "sub": "svc"}), 401, "sign_in_required"},
		"no subject":   {signApp(t, jwt.MapClaims{"role": "authenticated"}), 401, "sign_in_required"},
		"a forged key": {forged(t), 401, "invalid_token"},
		"an expired":   {userToken(t, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), 401, "invalid_token"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := nestedAPIPost(t, a, "interface", tc.bearer, createFields)
			if status != tc.status || body["error"] != tc.code {
				t.Fatalf("answer %d %v, want %d %s", status, body, tc.status, tc.code)
			}
		})
	}
}

// The same checks as the MCP route, from the models map and with no exposure, scope or field list.
func TestNestedAPIRefusesBeforeAnySQL(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}), nil)
	token := userToken(t)
	for _, tc := range []struct {
		name, table, body  string
		status             int
		code, path, column string
		max                float64
	}{
		{name: "a table that is no model", table: "secrets", body: createFields, status: 403, code: "not_exposed"},
		{name: "a relation that is not declared", table: "interface", body: `{"op":"create","children":{"ghost":{"create":[{"name":"a"}]}}}`,
			status: 400, code: "not_exposed", column: "ghost"},
		{name: "a relation over its max", table: "interface", body: `{"op":"create","children":{"fields":{"create":` + fieldRows(6) + `}}}`,
			status: 400, code: "too_many", path: "fields", max: 5},
		{name: "a create that carries updates", table: "interface", body: `{"op":"create","children":{"fields":{"update":[{"id":"a","name":"x"}]}}}`,
			status: 400, code: "invalid_body"},
		{name: "a child key in update and delete", table: "interface", body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"update":[{"id":"a","name":"x"}],"delete":[{"id":"a"}]}}}`,
			status: 400, code: "duplicate_key", path: "fields.delete[0]"},
		{name: "a foreign key sent by a child", table: "interface", body: `{"op":"create","children":{"fields":{"create":[{"interface_id":` + pid + `}]}}}`,
			status: 400, code: "not_exposed", column: "interface_id"},
		{name: "a body that is not json", table: "interface", body: `[`, status: 400, code: "invalid_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := nestedAPIPost(t, a, tc.table, token, tc.body)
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

// A relation holds to the operations its own ops declare, however the child model is used elsewhere.
func TestNestedAPIRefusesAnOperationTheRelationDoesNotDeclare(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}), func(p, _ *proxy.ModelMeta) {
		p.Children[0].Ops = []string{"create"}
	})
	status, body := nestedAPIPost(t, a, "interface", userToken(t),
		`{"op":"update","key":{"id":`+pid+`},"children":{"fields":{"delete":[{"id":"a"}]}}}`)
	if status != 400 || body["error"] != "not_exposed" || body["column"] != "fields" {
		t.Fatalf("answer %d %v, want 400 not_exposed on fields", status, body)
	}
}

// A model that keeps drafts is refused on either side, as on the MCP route: its writes are drafts, which
// the transaction path does not do.
func TestNestedAPIRefusesAModelThatKeepsDrafts(t *testing.T) {
	for name, mutate := range map[string]func(p, c *proxy.ModelMeta){
		"the parent": func(p, _ *proxy.ModelMeta) { p.Drafts = true },
		"the child":  func(_, c *proxy.ModelMeta) { c.Drafts = true },
	} {
		a := nestedAPIRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}), mutate)
		status, body := nestedAPIPost(t, a, "interface", userToken(t), createFields)
		if status != 400 || body["error"] != "not_exposed" {
			t.Errorf("drafts on %s: %d %v, want 400 not_exposed", name, status, body)
		}
	}
}

// 50 rows is the most a call may carry in all, whatever each relation's own max says.
func TestNestedAPIRefusesMoreThanFiftyRows(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}), func(p, _ *proxy.ModelMeta) { p.Children[0].Max = 0 })
	status, body := nestedAPIPost(t, a, "interface", userToken(t), `{"op":"create","children":{"fields":{"create":`+fieldRows(51)+`}}}`)
	if status != 400 || body["error"] != "too_many" || body["max"] != float64(proxy.AppMCPChildCeiling) {
		t.Fatalf("answer %d %v, want 400 too_many with max 50", status, body)
	}
}

func TestNestedAPIAnswers503WhenThereIsNoTransactionPath(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{}), nil)
	status, body := nestedAPIPost(t, a, "interface", userToken(t), createFields)
	if status != http.StatusServiceUnavailable || body["error"] != txwrite.CodeUnavailable || body["path"] != "" {
		t.Fatalf("answer %d %v, want 503 tx_path_unavailable with an empty path", status, body)
	}
}

// An app MCP token is not a user's: the audience guard keeps it off this route, proof or not.
func TestNestedAPIIsNotOpenToAnAppMCPToken(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}), nil)
	rec := a.do(http.MethodPost, nestedAPIPrefix+"interface", proven(signApp(t, appClaims(withScope(rw))), testMCPKey, createFields))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("an app MCP token: %d %s, want 401", rec.Code, rec.Body)
	}
}

// A project with no route manifest yet has no models, so every table reads as no model and is refused.
func TestNestedAPIHasNoModelsWithoutAManifest(t *testing.T) {
	n := nestedAPI{manifestFor: func(*http.Request) *proxy.RouteManifest { return nil }}
	if got := n.models(httptest.NewRequest(http.MethodPost, nestedAPIPrefix+"interface", nil)); got != nil {
		t.Errorf("models = %v, want none", got)
	}
}
