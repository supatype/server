package mcpserver

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// compositeModels hold a model keyed on two fields, with and without drafts, next to the one-field
// models of dataModels.
func compositeModels() StaticSchemaSource {
	models := dataModels()
	fields := []FieldSummary{
		{Name: "org", Type: "text", Required: true}, {Name: "seat", Type: "integer", Required: true}, {Name: "role", Type: "text"},
	}
	return append(models,
		ModelDetail{
			ModelSummary: ModelSummary{Name: "membership"},
			Table:        "memberships", PrimaryKey: "org", PrimaryKeys: []string{"org", "seat"}, Fields: fields,
		},
		ModelDetail{
			ModelSummary: ModelSummary{Name: "slot", Versions: true, Drafts: true},
			Table:        "slots", PrimaryKey: "org", PrimaryKeys: []string{"org", "seat"}, Fields: fields,
		},
	)
}

func compositeRig(t *testing.T, up *fakeUpstream) *dataRig {
	t.Helper()
	return newRigOver(t, compositeModels(), "editor", up, nil)
}

const (
	idRefusal      = "membership is keyed on org and seat: pass key, not id"
	keyRefusal     = "key must name org and seat (the key of membership)"
	draftsRefusal  = "drafts on a model keyed on several fields are not supported by this tool yet"
	membershipPath = "/studio/proxy/rest/v1/memberships?org=eq.acme&seat=eq.3"
)

func TestCompositeKeyUpdateFiltersOnEveryKeyField(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"org":"acme","seat":3,"role":"admin"}]`)
	out := compositeRig(t, up).ok(t, "update_record", args{
		"model": "membership", "key": args{"org": "acme", "seat": 3}, "values": args{"role": "admin"},
	})
	wantRequest{
		method: "PATCH", mode: "studio", path: membershipPath,
		header: map[string]string{"Prefer": "return=representation"}, body: `{"role":"admin"}`,
	}.check(t, up.only(t))
	if string(out["record"]) != `{"org":"acme","role":"admin","seat":3}` {
		t.Errorf("record = %s", out["record"])
	}
}

func TestCompositeKeyDeleteFiltersOnEveryKeyField(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"org":"acme","seat":3}]`)
	compositeRig(t, up).ok(t, "delete_record", args{"model": "membership", "key": args{"seat": "3", "org": "acme"}})
	wantRequest{
		method: "DELETE", mode: "studio", path: membershipPath,
		header: map[string]string{"Prefer": "return=representation"},
	}.check(t, up.only(t))
}

func TestCompositeKeyGetFiltersOnEveryKeyField(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"org":"acme","seat":3}]`)
	compositeRig(t, up).ok(t, "get_record", args{"model": "membership", "key": args{"org": "acme", "seat": 3}})
	wantRequest{method: "GET", mode: "studio", path: membershipPath}.check(t, up.only(t))
}

// An id on a model keyed on several fields would address every row that shares its first key
// field, so it is refused before anything is sent.
func TestCompositeKeyRefusesAnIdWithoutAnyRequest(t *testing.T) {
	for _, tool := range []string{"get_record", "update_record", "delete_record"} {
		t.Run(tool, func(t *testing.T) {
			up := &fakeUpstream{}
			in := args{"model": "membership", "id": "acme", "values": args{"role": "x"}}
			if tool != "update_record" {
				delete(in, "values")
			}
			if msg := compositeRig(t, up).fails(t, tool, in); msg != idRefusal {
				t.Errorf("message = %q, want %q", msg, idRefusal)
			}
			if up.count() != 0 {
				t.Fatalf("%s sent %d requests on an id: %+v", tool, up.count(), up.requests)
			}
		})
	}
}

func TestCompositeKeyMustNameExactlyTheKeyFields(t *testing.T) {
	bad := map[string]any{
		"missing field": args{"org": "acme"},
		"extra field":   args{"org": "acme", "seat": 3, "role": "admin"},
		"wrong field":   args{"org": "acme", "slot": 3},
		"empty":         args{},
		"absent":        nil,
	}
	for name, key := range bad {
		t.Run(name, func(t *testing.T) {
			up := &fakeUpstream{}
			in := args{"model": "membership", "values": args{"role": "x"}}
			if key != nil {
				in["key"] = key
			}
			if msg := compositeRig(t, up).fails(t, "update_record", in); msg != keyRefusal {
				t.Errorf("message = %q, want %q", msg, keyRefusal)
			}
			if up.count() != 0 {
				t.Fatalf("a partial key sent %d requests: %+v", up.count(), up.requests)
			}
		})
	}
}

func TestCompositeKeyValuesAreStringsOrNumbers(t *testing.T) {
	for name, seat := range map[string]any{"bool": true, "null": nil, "object": args{"a": 1}, "array": []int{1}, "blank": " "} {
		t.Run(name, func(t *testing.T) {
			up := &fakeUpstream{}
			msg := compositeRig(t, up).fails(t, "get_record", args{"model": "membership", "key": args{"org": "acme", "seat": seat}})
			if !strings.Contains(msg, `key field "seat"`) {
				t.Errorf("message = %q, want it to name the key field", msg)
			}
			if up.count() != 0 {
				t.Fatalf("a bad key value sent %d requests", up.count())
			}
		})
	}
}

func TestOneFieldKeyRefusesAKeyObject(t *testing.T) {
	up := &fakeUpstream{}
	msg := compositeRig(t, up).fails(t, "get_record", args{"model": "note", "key": args{"slug": "a"}})
	if msg != "note is keyed on slug: pass id, not key" || up.count() != 0 {
		t.Errorf("message = %q, requests = %d", msg, up.count())
	}
}

// The drafts tools address a record by one key field, so on a composite model they refuse.
func TestDraftsToolsRefuseACompositeModel(t *testing.T) {
	tools := map[string]args{
		"save_draft":    {"values": args{"role": "x"}},
		"publish":       {},
		"unpublish":     {},
		"preview_link":  {},
		"list_versions": {},
		"update_record": {"values": args{"role": "x"}, "key": args{"org": "acme", "seat": 3}},
		"create_record": {"values": args{"org": "acme", "seat": 3}},
	}
	for tool, extra := range tools {
		t.Run(tool, func(t *testing.T) {
			up := &fakeUpstream{}
			in := args{"model": "slot", "id": "acme"}
			for k, v := range extra {
				in[k] = v
			}
			if tool == "update_record" || tool == "create_record" {
				delete(in, "id")
			}
			if msg := compositeRig(t, up).fails(t, tool, in); !strings.Contains(msg, draftsRefusal) {
				t.Errorf("message = %q, want it to contain %q", msg, draftsRefusal)
			}
			if up.count() != 0 {
				t.Fatalf("%s sent %d requests on a composite drafts model: %+v", tool, up.count(), up.requests)
			}
		})
	}
}

func TestDescribeModelListsEveryKeyField(t *testing.T) {
	out := compositeRig(t, &fakeUpstream{}).ok(t, "describe_model", args{"name": "membership"})
	if string(out["primaryKeys"]) != `["org","seat"]` || string(out["primaryKey"]) != `""` {
		t.Errorf("primaryKey = %s, primaryKeys = %s", out["primaryKey"], out["primaryKeys"])
	}
	one := compositeRig(t, &fakeUpstream{}).ok(t, "describe_model", args{"name": "note"})
	if _, has := one["primaryKeys"]; has || string(one["primaryKey"]) != `"slug"` {
		t.Errorf("a one-field model must keep its describe_model answer, got %s", one)
	}
}

// A key that is not an object never reaches the tool: the schema the model was given refuses it.
func TestCompositeKeyThatIsNotAnObjectIsRefused(t *testing.T) {
	up := &fakeUpstream{}
	msg := compositeRig(t, up).fails(t, "get_record", args{"model": "membership", "key": "acme"})
	if !strings.Contains(msg, "key") || up.count() != 0 {
		t.Errorf("message = %q, requests = %d", msg, up.count())
	}
}

// A model the gateway reports with an array key is described with every key field in declared
// order, and the one-field answer is unchanged.
func TestGatewaySchemaSourceDescribesACompositeKey(t *testing.T) {
	models := `{"Membership":{"table":"memberships","primaryKey":["org","seat"]},"Note":{"primaryKey":"slug"}}`
	src := GatewaySchemaSource{Upstream: modelsUpstream(200, models).reply(200, models)}
	got, err := src.Model(context.Background(), testCaller(testTenant), "Membership")
	if err != nil {
		t.Fatal(err)
	}
	if got.PrimaryKey != "" || !slices.Equal(got.PrimaryKeys, []string{"org", "seat"}) {
		t.Errorf("Membership key = %q %v", got.PrimaryKey, got.PrimaryKeys)
	}
	one, err := src.Model(context.Background(), testCaller(testTenant), "Note")
	if err != nil || one.PrimaryKey != "slug" || one.PrimaryKeys != nil {
		t.Errorf("Note = %+v, %v", one, err)
	}
}

func TestJoinAndNamesEveryKeyField(t *testing.T) {
	for in, want := range map[string]string{"a": "a", "a,b": "a and b", "a,b,c": "a, b and c"} {
		if got := joinAnd(strings.Split(in, ",")); got != want {
			t.Errorf("joinAnd(%q) = %q, want %q", in, got, want)
		}
	}
}

// A key field's number is filtered on as written.
func TestCompositeKeyNumbersAreFilteredAsWritten(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"org":"a","seat":2.5}]`)
	compositeRig(t, up).ok(t, "get_record", args{"model": "membership", "key": args{"org": "a", "seat": 2.5}})
	wantRequest{method: "GET", mode: "studio", path: "/studio/proxy/rest/v1/memberships?org=eq.a&seat=eq.2.5"}.check(t, up.only(t))
}
