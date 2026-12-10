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

const (
	slotIDRefusal  = "slot is keyed on org and seat: pass key, not id"
	slotKeyRefusal = "key must name org and seat (the key of slot)"
	rpcPath        = "/studio/proxy/rest/v1/rpc/"
)

var supatypeProfile = map[string]string{"Content-Profile": "supatype"}

// The drafts tools address a record of a composite model by a key object that names every key field,
// and send it as record_key beside no record_id.
func TestDraftsToolsSendRecordKeyForACompositeModel(t *testing.T) {
	key := args{"org": "acme", "seat": 3}
	cases := []struct {
		tool  string
		extra args
		path  string
		body  string
	}{
		{"save_draft", args{"values": args{"role": "x"}}, rpcPath + "create_draft", `{"model_table":"slots","record_key":{"org":"acme","seat":"3"},"data":{"role":"x"}}`},
		{"update_record", args{"values": args{"role": "x"}}, rpcPath + "create_draft", `{"model_table":"slots","record_key":{"org":"acme","seat":"3"},"data":{"role":"x"}}`},
		{"publish", args{}, rpcPath + "publish", `{"model_table":"slots","record_key":{"org":"acme","seat":"3"}}`},
		{"publish", args{"version": 3, "locales": []string{"en"}}, rpcPath + "publish", `{"model_table":"slots","record_key":{"org":"acme","seat":"3"},"version":3,"locales":["en"]}`},
		{"unpublish", args{"locales": []string{"fr"}}, rpcPath + "unpublish", `{"model_table":"slots","record_key":{"org":"acme","seat":"3"},"locales":["fr"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			up := (&fakeUpstream{}).reply(200, `{}`)
			in := args{"model": "slot", "key": key}
			for k, v := range tc.extra {
				in[k] = v
			}
			compositeRig(t, up).ok(t, tc.tool, in)
			wantRequest{method: "POST", mode: "studio", path: tc.path, header: supatypeProfile, body: tc.body}.check(t, up.only(t))
		})
	}
}

func TestPreviewLinkSendsRecordKeyForACompositeModel(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{"code":"c"}`)
	compositeRig(t, up).ok(t, "preview_link", args{"model": "slot", "key": args{"seat": "3", "org": "acme"}, "ttl": 60})
	wantRequest{
		method: "POST", path: "/admin/preview-links",
		body: `{"model":"slots","recordKey":{"org":"acme","seat":"3"},"scope":"record","ttl":60}`,
	}.check(t, up.only(t))
}

func TestListVersionsFiltersOnEveryRecordColumnOfACompositeModel(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"id":"v1","version":1}]`)
	out := compositeRig(t, up).ok(t, "list_versions", args{"model": "slot", "key": args{"org": "acme", "seat": 3}})
	wantRequest{
		method: "GET", mode: "studio",
		path: "/studio/proxy/rest/v1/slots_versions?order=version.desc&record_org=eq.acme&record_seat=eq.3" +
			"&select=id%2Cversion%2Cstatus%2Ccreated_at%2Ccreated_by%2Cpublished_locales%2Cscheduled_locales",
	}.check(t, up.only(t))
	if string(out["versions"]) != `[{"id":"v1","version":1}]` {
		t.Errorf("output = %s", out)
	}
}

func TestCreateRecordOnACompositeDraftsModelAnswersItsRecordKey(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{"record_key":{"org":"acme","seat":3},"version":1}`)
	out := compositeRig(t, up).ok(t, "create_record", args{"model": "slot", "values": args{"org": "acme", "seat": 3}})
	wantRequest{
		method: "POST", mode: "studio", path: rpcPath + "create_record", header: supatypeProfile,
		body: `{"model_table":"slots","data":{"org":"acme","seat":3}}`,
	}.check(t, up.only(t))
	if string(out["record_key"]) != `{"org":"acme","seat":3}` || string(out["status"]) != `"draft"` {
		t.Errorf("output = %s", out)
	}
	if _, has := out["record_id"]; has {
		t.Errorf("a composite create answered a record_id: %s", out)
	}
	if !strings.Contains(string(out["note"]), "publish with this record_key") {
		t.Errorf("note = %s", out["note"])
	}
}

func TestSaveDraftOnACompositeModelAnswersTheKeyItWasGiven(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{}`)
	out := compositeRig(t, up).ok(t, "save_draft", args{"model": "slot", "key": args{"org": "acme", "seat": 3}, "values": args{"role": "x"}})
	if string(out["record_key"]) != `{"org":"acme","seat":3}` {
		t.Errorf("output = %s", out)
	}
	if _, has := out["record_id"]; has {
		t.Errorf("a composite save answered a record_id: %s", out)
	}
}

func TestACreateAnswerThatNamesNoRecordIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, model, body string }{{"composite", "slot", `{"version":1}`}, {"one field", "post", `{"version":1}`}} {
		up := (&fakeUpstream{}).reply(200, tc.body)
		msg := compositeRig(t, up).fails(t, "create_record", args{"model": tc.model, "values": args{"title": "T", "org": "a", "seat": 1}})
		if !strings.Contains(msg, "did not say its record_id or record_key") {
			t.Errorf("%s: message = %q", tc.name, msg)
		}
	}
}

// A key that does not fit the model is refused before anything is sent, in every drafts tool.
func TestDraftsToolsRefuseARecordNamedTheWrongWay(t *testing.T) {
	tools := []string{"save_draft", "publish", "unpublish", "preview_link", "list_versions", "update_record"}
	for _, tool := range tools {
		for name, tc := range map[string]struct {
			model string
			in    args
			want  string
		}{
			"an id on a composite model":   {"slot", args{"id": "acme"}, slotIDRefusal},
			"a partial key":                {"slot", args{"key": args{"org": "acme"}}, slotKeyRefusal},
			"an extra key part":            {"slot", args{"key": args{"org": "acme", "seat": 3, "role": "x"}}, slotKeyRefusal},
			"no key at all":                {"slot", args{}, slotKeyRefusal},
			"a key on a one-field model":   {"post", args{"key": args{"id": "p1"}}, "post is keyed on id: pass id, not key"},
			"neither on a one-field model": {"post", args{}, "id is required"},
		} {
			t.Run(tool+"/"+name, func(t *testing.T) {
				up := &fakeUpstream{}
				in := args{"model": tc.model}
				if tool == "save_draft" || tool == "update_record" {
					in["values"] = args{"role": "x", "title": "t"}
				}
				for k, v := range tc.in {
					in[k] = v
				}
				if msg := compositeRig(t, up).fails(t, tool, in); !strings.Contains(msg, tc.want) {
					t.Errorf("message = %q, want it to contain %q", msg, tc.want)
				}
				if up.count() != 0 {
					t.Fatalf("%s sent %d requests: %+v", tool, up.count(), up.requests)
				}
			})
		}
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
