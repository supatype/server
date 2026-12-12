package gateway

import (
	jwt "github.com/golang-jwt/jwt/v5"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// Version settings and has-one children on the nested routes: everything refused before any SQL, and the
// plan the accepted calls become. The rows' rules against a database are in nested_rest_live_test.go.

// versioned makes the parent a model that keeps versions.
func versioned(p, _ *proxy.ModelMeta) { p.Versions = true }

// withDetail adds a has-one relation "detail" to the parent, over a table of its own keyed by the parent.
func withDetail(p *proxy.ModelMeta, _ *proxy.ModelMeta) {
	p.Children = append(p.Children, proxy.AppMCPChild{
		Field: "detail", Kind: proxy.ChildHasOne, Table: "interface_detail", Schema: "public",
		ForeignKey: []string{"id"}, References: []string{"id"}, Ops: []string{"create", "update"}, Max: 1,
	})
}

func detailModels(mutate func(p, c *proxy.ModelMeta)) map[string]proxy.ModelMeta {
	models := nestedModels(func(p, c *proxy.ModelMeta) {
		withDetail(p, c)
		if mutate != nil {
			mutate(p, c)
		}
	})
	models["InterfaceDetail"] = proxy.ModelMeta{
		Table:  "interface_detail",
		Fields: []proxy.ModelField{{Name: "id", Type: "uuid"}, {Name: "notes", Type: "text"}},
	}
	return models
}

// readModels reads body as the signed-in route does, against the models map.
func readModels(models map[string]proxy.ModelMeta, body string) (*nestedCall, *appRefusal) {
	r := httptest.NewRequest(http.MethodPost, nestedAPIPrefix+"interface", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return readNestedWith(r, modelRules{models: models}, "public", "interface")
}

const withSettings = `{"op":"create","record":{"name":"x"},"children":{"fields":{"create":[{"name":"a"}]}},`

func TestVersionSettingsAreRefusedWithTheFieldNamed(t *testing.T) {
	long := strings.Repeat("x", maxChangeSummary+1)
	for name, tc := range map[string]struct {
		body, code, column string
		mutate             func(p, c *proxy.ModelMeta)
	}{
		"a bump that is not one":      {`"version_bump":"huge"}`, "invalid_version_bump", "version_bump", versioned},
		"a summary over the limit":    {`"change_summary":"` + long + `"}`, "change_summary_too_long", "change_summary", versioned},
		"an expected that is no ver":  {`"expected_version":"1.0"}`, "invalid_expected_version", "expected_version", versioned},
		"an expected with a letter":   {`"expected_version":"v1.0.0"}`, "invalid_expected_version", "expected_version", versioned},
		"a bump on an unversioned":    {`"version_bump":"minor"}`, "not_versioned", "version_bump", nil},
		"a summary on an unversioned": {`"change_summary":"why"}`, "not_versioned", "change_summary", nil},
		"an expected on unversioned":  {`"expected_version":"3"}`, "not_versioned", "expected_version", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, ref := readModels(nestedModels(tc.mutate), withSettings+tc.body)
			if ref == nil || ref.status != http.StatusBadRequest || ref.code != tc.code || ref.column != tc.column {
				t.Fatalf("refusal = %+v, want 400 %s on %s", ref, tc.code, tc.column)
			}
		})
	}
}

func TestVersionSettingsBecomeTransactionSettingsBeforeAnyWrite(t *testing.T) {
	call, ref := readModels(nestedModels(versioned), withSettings+
		`"version_bump":"minor","change_summary":"added a field","expected_version":"1.0.1"}`)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	built := call.build(tablesFor())
	want := []txwrite.Setting{
		{Name: "supatype.version_bump", Value: "minor"},
		{Name: "supatype.change_summary", Value: "added a field"},
		{Name: "supatype.expected_version", Value: "1.0.1"},
	}
	if len(built.plan.Settings) != len(want) {
		t.Fatalf("settings = %+v, want %+v", built.plan.Settings, want)
	}
	for i, s := range want {
		if built.plan.Settings[i] != s {
			t.Errorf("setting %d = %+v, want %+v", i, built.plan.Settings[i], s)
		}
	}
}

func TestEveryBumpTheContractNamesIsAccepted(t *testing.T) {
	for _, bump := range []string{"major", "minor", "patch"} {
		if _, ref := readModels(nestedModels(versioned), withSettings+`"version_bump":"`+bump+`"}`); ref != nil {
			t.Errorf("%s refused: %+v", bump, ref)
		}
	}
}

func TestAnIntegerExpectedVersionIsAcceptedAndNoneSetsNothing(t *testing.T) {
	call, ref := readModels(nestedModels(versioned), withSettings+`"expected_version":"7"}`)
	if ref != nil || len(call.build(tablesFor()).plan.Settings) != 1 {
		t.Fatalf("an integer expected version: ref %+v", ref)
	}
	call, ref = readModels(nestedModels(versioned), strings.TrimSuffix(withSettings, ",")+"}")
	if ref != nil || len(call.build(tablesFor()).plan.Settings) != 0 {
		t.Fatalf("no settings sent: ref %+v, plan %+v", ref, call)
	}
}

func TestTheMCPRouteTakesNoVersionSettings(t *testing.T) {
	app := nestedAppMCP(func(p, _ *proxy.AppMCPModel) { p.Versions = true })
	_, ref := nestedRead(t, app, "interface", withSettings+`"version_bump":"patch"}`, rw)
	if ref == nil || ref.status != http.StatusBadRequest || ref.code != "not_exposed" || ref.column != "version_bump" {
		t.Fatalf("refusal = %+v, want 400 not_exposed on version_bump", ref)
	}
}

func TestAHasOneChildIsCreatedKeyedByTheParent(t *testing.T) {
	call, ref := readModels(detailModels(nil), `{"op":"create","record":{"name":"x"},"children":{"detail":{"create":[{"notes":"n"}]}}}`)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	tables := nestedTables{
		parent:   tablesFor().parent,
		children: map[string]txwrite.Table{"detail": {Schema: "public", Name: "interface_detail", Key: []string{"id"}, Columns: map[string]string{"id": "uuid", "notes": "text"}}},
	}
	steps := call.build(tables).plan.Steps
	if len(steps) != 2 || steps[1].Op != txwrite.OpInsert || steps[1].Rows[0].From["id"] != (txwrite.Ref{Step: 0, Row: 0, Column: "id"}) {
		t.Fatalf("steps = %+v, want the detail inserted with its key taken from the parent", steps)
	}
}

func TestAHasOneChildIsUpdatedByTheParentsKeyAlone(t *testing.T) {
	call, ref := readModels(detailModels(nil), `{"op":"update","key":{"id":`+pid+`},"children":{"detail":{"update":[{"notes":"n2"}]}}}`)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	tables := nestedTables{
		parent:   tablesFor().parent,
		children: map[string]txwrite.Table{"detail": {Schema: "public", Name: "interface_detail", Key: []string{"id"}, Columns: map[string]string{"id": "uuid", "notes": "text"}}},
	}
	steps := call.build(tables).plan.Steps
	if len(steps) != 1 || steps[0].Op != txwrite.OpUpdate {
		t.Fatalf("steps = %+v, want one update of the detail", steps)
	}
	if m := steps[0].Rows[0].Match; len(m) != 1 || m["id"] != "6f1c0000-0000-0000-0000-000000000001" {
		t.Errorf("match = %v, want the detail matched on the parent's key only", m)
	}
}

func TestAHasOneChildRefusesWhatItCannotDo(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		mutate func(p, c *proxy.ModelMeta)
	}{
		"a delete":                {`{"op":"update","key":{"id":` + pid + `},"children":{"detail":{"delete":[{"id":"x"}]}}}`, nil},
		"two rows":                {`{"op":"create","children":{"detail":{"create":[{"notes":"a"},{"notes":"b"}]}}}`, nil},
		"a create and an update":  {`{"op":"update","key":{"id":` + pid + `},"children":{"detail":{"create":[{"notes":"a"}],"update":[{"notes":"b"}]}}}`, nil},
		"an update with no field": {`{"op":"update","key":{"id":` + pid + `},"children":{"detail":{"update":[{}]}}}`, nil},
		"a delete the manifest allows": {`{"op":"update","key":{"id":` + pid + `},"children":{"detail":{"delete":[{"id":"x"}]}}}`,
			func(p, _ *proxy.ModelMeta) { p.Children[1].Ops = []string{"create", "update", "delete"} }},
	} {
		t.Run(name, func(t *testing.T) {
			call, ref := readModels(detailModels(tc.mutate), tc.body)
			if ref == nil {
				var txErr *txwrite.Error
				if ref, txErr = call.check(); ref == nil && txErr == nil {
					t.Fatal("the call was accepted")
				}
			}
		})
	}
}

func TestTheMCPRouteRefusesAHasOneChild(t *testing.T) {
	app := nestedAppMCP(func(p, _ *proxy.AppMCPModel) {
		p.Children = append(p.Children, proxy.AppMCPChild{
			Field: "detail", Kind: proxy.ChildHasOne, Table: "interface_detail", Schema: "public",
			ForeignKey: []string{"id"}, References: []string{"id"}, Ops: []string{"create"}, Max: 1,
		})
	})
	app.Models = append(app.Models, proxy.AppMCPModel{Model: "Detail", Schema: "public", Table: "interface_detail", Operations: []string{"create"}, Key: []string{"id"},
		Fields: []proxy.AppMCPField{{Name: "notes", Type: "text", Writable: true}}})
	_, ref := nestedRead(t, app, "interface", `{"op":"create","children":{"detail":{"create":[{"notes":"n"}]}}}`, rw)
	if ref == nil || ref.status != http.StatusBadRequest || ref.code != "not_exposed" || ref.column != "detail" {
		t.Fatalf("refusal = %+v, want 400 not_exposed on detail", ref)
	}
}

func TestAnOlderManifestsChildIsAHasMany(t *testing.T) {
	if (proxy.AppMCPChild{}).IsHasOne() || !(proxy.AppMCPChild{Kind: proxy.ChildHasOne}).IsHasOne() {
		t.Error("a child with no kind must read as a has-many, and only hasOne as a has-one")
	}
	if got := (proxy.AppMCPChild{Kind: proxy.ChildHasOne, Max: 50}).EffectiveMax(); got != 1 {
		t.Errorf("a has-one's cap = %d, want 1", got)
	}
}

// What the route and the bulk path answer when the engine's write rules refuse a row or the commit.
func TestWriteRuleErrorsAnswerWithTheContractBody(t *testing.T) {
	for _, tc := range []struct {
		err    *txwrite.Error
		status int
		want   map[string]any
	}{
		{&txwrite.Error{Status: 409, Code: txwrite.CodeVersionConflict, Message: "The record changed since it was read.", Expected: "1.0.1", Current: "1.0.2"}, 409,
			map[string]any{"code": "version_conflict", "message": "The record changed since it was read.", "expected_version": "1.0.1", "current_version": "1.0.2"}},
		{&txwrite.Error{Status: 403, Code: txwrite.CodeImmutableColumn, Message: "m", Column: "organization_id", Path: "fields.update[0]"}, 403,
			map[string]any{"code": "immutable_column", "message": "m", "column": "organization_id"}},
		{&txwrite.Error{Status: 403, Code: txwrite.CodeInheritMismatch, Message: "m", Column: "organization_id"}, 403,
			map[string]any{"code": "inherit_mismatch", "message": "m", "column": "organization_id"}},
		{&txwrite.Error{Status: 403, Code: txwrite.CodeRecordNotVisible, Message: "m", Key: "7"}, 403,
			map[string]any{"code": "record_not_visible", "message": "m", "key": "7"}},
		{&txwrite.Error{Status: 403, Code: txwrite.CodeParentNotVisible, Message: "m", Column: "interface_id"}, 403,
			map[string]any{"code": "parent_not_visible", "message": "m", "column": "interface_id"}},
	} {
		for _, withPath := range []bool{true, false} {
			rec := &recorderWriter{header: http.Header{}}
			writeTxError(rec, tc.err, withPath)
			got := bodyOf(rec.body)
			if rec.status != tc.status || !sameJSON(got, tc.want) {
				t.Errorf("%s (path %v): %d %v, want %d %v", tc.err.Code, withPath, rec.status, got, tc.status, tc.want)
			}
		}
	}
}

// A has-one has no delete, even where a manifest lists one: the relation is refused, not the row.
func TestAHasOneDeleteIsRefusedAsARelationNotExposed(t *testing.T) {
	_, ref := readModels(detailModels(func(p, _ *proxy.ModelMeta) { p.Children[1].Ops = []string{"create", "update", "delete"} }),
		`{"op":"update","key":{"id":`+pid+`},"children":{"detail":{"delete":[{"id":"x"}]}}}`)
	if ref == nil || ref.code != "not_exposed" || ref.column != "detail" {
		t.Fatalf("refusal = %+v, want not_exposed on detail", ref)
	}
}

// The Studio write guard reads a nested body as a map with exact keys, and Go would read the same body into
// a struct without regard to case. A key that is not spelled exactly is refused, so a body the guard cannot
// see into is never one the route would honour.
func TestANestedBodyWithAKeyInTheWrongCaseIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"RECORD":       `{"op":"create","RECORD":{"name":"x"},"children":{"fields":{"create":[{"name":"a"}]}}}`,
		"Record":       `{"op":"create","Record":{"name":"x"},"children":{"fields":{"create":[{"name":"a"}]}}}`,
		"Children":     `{"op":"create","record":{"name":"x"},"Children":{"fields":{"create":[{"name":"a"}]}}}`,
		"OP":           `{"OP":"create","record":{"name":"x"},"children":{"fields":{"create":[{"name":"a"}]}}}`,
		"KEY":          `{"op":"update","KEY":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`,
		"CREATE":       `{"op":"create","record":{"name":"x"},"children":{"fields":{"CREATE":[{"name":"a"}]}}}`,
		"Update":       `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"Update":[{"id":"a","name":"x"}]}}}`,
		"DELETE":       `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"DELETE":[{"id":"a"}]}}}`,
		"VERSION_BUMP": `{"op":"create","VERSION_BUMP":"major","children":{"fields":{"create":[{"name":"a"}]}}}`,
		"a stranger":   `{"op":"create","extra":1,"children":{"fields":{"create":[{"name":"a"}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, ref := readModels(nestedModels(versioned), body)
			if ref == nil || ref.status != http.StatusBadRequest || ref.code != "invalid_body" {
				t.Fatalf("refusal = %+v, want 400 invalid_body", ref)
			}
			if _, ref = nestedRead(t, nestedAppMCP(nil), "interface", body, rw); ref == nil || ref.code != "invalid_body" {
				t.Fatalf("MCP route refusal = %+v, want invalid_body", ref)
			}
		})
	}
}

// A token with no exp is as good on this route as on the REST mount: PostgREST checks exp when a token
// carries one and does not require it, and the gateway adds no check of its own on /rest/v1. An expired
// token is refused on both.
func TestNestedAPIAcceptsATokenWithNoExpiryAsRESTDoes(t *testing.T) {
	a := nestedAPIRig(t, txwrite.New(txwrite.Config{}), nil)
	noExp := userToken(t, func(c jwt.MapClaims) { delete(c, "exp") })
	status, body := nestedAPIPost(t, a, "interface", noExp, createFields)
	if status != http.StatusServiceUnavailable || body["error"] != txwrite.CodeUnavailable {
		t.Fatalf("a token with no exp: %d %v, want past authentication (503 tx_path_unavailable)", status, body)
	}
}

func TestTheNestedRouteWritesAsAUserNotAsTheAppMCP(t *testing.T) {
	n := nestedAPI{restSchema: func(*http.Request) string { return "public" }}
	r := httptest.NewRequest(http.MethodPost, nestedAPIPrefix+"interface", nil)
	r.Header.Set(viaHeader, viaMCP)
	r.Header.Set(mcpClientHeader, "forged")
	id := n.identity(r, jwt.MapClaims{"sub": "u"})
	if !id.Direct {
		t.Error("the nested route's identity is not direct, so its writes would be reported as the app MCP's")
	}
	if r.Header.Get(viaHeader) != "" || r.Header.Get(mcpClientHeader) != "" {
		t.Errorf("a caller's own MCP marks reached the hooks: %v", r.Header)
	}
}
