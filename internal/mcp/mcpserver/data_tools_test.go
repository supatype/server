package mcpserver

import (
	"strings"
	"testing"
)

type args = map[string]any

func TestListRecordsRequestShape(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"slug":"a"}]`)
	up.replies[0].Header = map[string][]string{"Content-Range": {"10-10/42"}}
	rig := newRig(t, "editor", up, nil)

	out := rig.ok(t, "list_records", args{
		"model": "note", "filter": args{"rank": "gte.3"}, "order": "rank.desc",
		"limit": 5, "offset": 10, "columns": []string{"slug", "rank"},
	})

	wantRequest{
		method: "GET", mode: "studio", header: map[string]string{"Prefer": "count=exact"},
		path: "/studio/proxy/rest/v1/notes?limit=5&offset=10&order=rank.desc&rank=gte.3&select=slug%2Crank",
	}.check(t, up.only(t))
	if string(out["records"]) != `[{"slug":"a"}]` || string(out["count"]) != "42" {
		t.Errorf("output = %s", out)
	}
}

func TestListRecordsDefaultsAndDraftView(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "admin", up, nil)

	out := rig.ok(t, "list_records", args{"model": "post", "draft": true})

	wantRequest{
		method: "GET", mode: "elevated", path: "/studio/proxy/rest/v1/posts?limit=20",
		header: map[string]string{"Prefer": "count=exact", "Accept-Profile": "draft"},
	}.check(t, up.only(t))
	if _, has := out["count"]; has {
		t.Errorf("no Content-Range total came back, so there is no count: %s", out)
	}
	if string(out["records"]) != "[]" {
		t.Errorf("records = %s", out["records"])
	}
}

func TestListRecordsEncodesEverything(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "editor", up, nil)
	rig.ok(t, "list_records", args{"model": "note", "filter": args{"text": "ilike.*a&b=c#d*"}})
	wantRequest{
		method: "GET", mode: "studio", header: map[string]string{"Prefer": "count=exact"},
		path: "/studio/proxy/rest/v1/notes?limit=20&text=ilike.%2Aa%26b%3Dc%23d%2A",
	}.check(t, up.only(t))
}

func TestListRecordsRejectsWhatCouldSmuggleQueryParams(t *testing.T) {
	cases := map[string]args{
		"unknown column":          {"filter": args{"nope": "eq.1"}},
		"select as a filter":      {"filter": args{"select": "eq.1"}},
		"or as a filter":          {"filter": args{"or": "(rank.eq.1)"}},
		"operator not on list":    {"filter": args{"rank": "fts.1"}},
		"no operator":             {"filter": args{"rank": "3"}},
		"operator without dot":    {"filter": args{"rank": "eq"}},
		"negation":                {"filter": args{"rank": "not.eq.1"}},
		"quantified operator":     {"filter": args{"rank": "eq(any).1"}},
		"upper case operator":     {"filter": args{"rank": "EQ.1"}},
		"order on unknown":        {"order": "nope.asc"},
		"order direction":         {"order": "rank.sideways"},
		"order smuggles a column": {"order": "rank.desc,secret"},
		"limit too big":           {"limit": 101},
		"limit zero":              {"limit": 0},
		"negative offset":         {"offset": -1},
		"unknown column selected": {"columns": []string{"slug", "nope"}},
		"draft on a plain model":  {"draft": true},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			up := &fakeUpstream{}
			rig := newRig(t, "editor", up, nil)
			in := args{"model": "note"}
			for k, v := range extra {
				in[k] = v
			}
			rig.fails(t, "list_records", in)
			if up.count() != 0 {
				t.Fatalf("a rejected query reached the gateway: %+v", up.requests)
			}
		})
	}
}

func TestEveryAllowedOperatorPasses(t *testing.T) {
	for _, op := range []string{"eq", "neq", "gt", "gte", "lt", "lte", "like", "ilike", "is", "in", "cs", "cd"} {
		up := &fakeUpstream{}
		newRig(t, "editor", up, nil).ok(t, "list_records", args{"model": "note", "filter": args{"rank": op + ".(1,2)"}})
		if up.count() != 1 {
			t.Errorf("operator %s was refused", op)
		}
	}
}

// argsFor is a call to the tool that names the model and carries only the inputs
// that tool declares: the schemas refuse any other property.
func argsFor(tool, model string) args {
	in := args{"model": model}
	switch tool {
	case "list_records":
	case "create_record":
		in["values"] = args{"a": 1}
	case "update_record", "save_draft":
		in["id"], in["values"] = "1", args{"a": 1}
	default:
		in["id"] = "1"
	}
	return in
}

var dataToolNames = []string{
	"list_records", "get_record", "create_record", "update_record", "delete_record",
	"save_draft", "publish", "unpublish", "preview_link", "list_versions",
}

func TestUnknownModelIsAToolError(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "admin", up, nil)
	for _, tool := range dataToolNames {
		msg := rig.fails(t, tool, argsFor(tool, "ghost"))
		if !strings.Contains(msg, `unknown model "ghost"`) || !strings.Contains(msg, "list_models") {
			t.Errorf("%s: message %q should name the model and point at list_models", tool, msg)
		}
	}
	if up.count() != 0 {
		t.Fatal("an unknown model reached the gateway")
	}
}

func TestGetRecord(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"slug":"abc","text":"hi"}]`)
	rig := newRig(t, "editor", up, nil)
	out := rig.ok(t, "get_record", args{"model": "note", "id": "a b&c"})
	wantRequest{method: "GET", mode: "studio", path: "/studio/proxy/rest/v1/notes?slug=eq.a+b%26c"}.check(t, up.only(t))
	if string(out["record"]) != `{"slug":"abc","text":"hi"}` {
		t.Errorf("record = %s", out["record"])
	}
}

func TestGetRecordDraftViewAndMissing(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "editor", up, nil)
	msg := rig.fails(t, "get_record", args{"model": "post", "id": "p1", "draft": true})
	if !strings.Contains(msg, "no record with that id") {
		t.Errorf("message = %q", msg)
	}
	wantRequest{
		method: "GET", mode: "studio", path: "/studio/proxy/rest/v1/posts?id=eq.p1",
		header: map[string]string{"Accept-Profile": "draft"},
	}.check(t, up.only(t))
	rig.fails(t, "get_record", args{"model": "note", "id": ""})
	rig.fails(t, "get_record", args{"model": "note", "id": "x", "draft": true})
}

func TestCreateRecordOnAModelWithoutDrafts(t *testing.T) {
	up := (&fakeUpstream{}).reply(201, `[{"slug":"a","text":"hi"}]`)
	rig := newRig(t, "editor", up, nil)
	out := rig.ok(t, "create_record", args{"model": "note", "values": args{"slug": "a", "text": "hi"}})
	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/notes",
		header: map[string]string{"Prefer": "return=representation"}, body: `{"slug":"a","text":"hi"}`,
	}.check(t, up.only(t))
	if string(out["record"]) != `{"slug":"a","text":"hi"}` {
		t.Errorf("record = %s", out["record"])
	}
}

func TestCreateRecordOnADraftsModelIsAnUnpublishedDraft(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{"record_id":"p9"}`)
	rig := newRig(t, "editor", up, nil)
	out := rig.ok(t, "create_record", args{"model": "post", "values": args{"title": "T"}})
	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/rpc/create_record",
		header: map[string]string{"Content-Profile": "supatype"}, body: `{"model_table":"posts","data":{"title":"T"}}`,
	}.check(t, up.only(t))
	if string(out["record_id"]) != `"p9"` || string(out["status"]) != `"draft"` {
		t.Errorf("output = %s", out)
	}
	if !strings.Contains(string(out["note"]), "publish") {
		t.Errorf("the output must say the record is unpublished until publish: %s", out["note"])
	}
}

func TestCreateAndUpdateNeedValues(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "editor", up, nil)
	for _, tool := range []string{"create_record", "update_record", "save_draft"} {
		rig.fails(t, tool, args{"model": "post", "id": "p1", "values": args{}})
		rig.fails(t, tool, args{"model": "post", "id": "p1"})
	}
	if up.count() != 0 {
		t.Fatal("empty values reached the gateway")
	}
}

func TestUpdateRecordOnAModelWithoutDrafts(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"slug":"a","text":"new"}]`)
	rig := newRig(t, "editor", up, nil)
	out := rig.ok(t, "update_record", args{"model": "note", "id": "a", "values": args{"text": "new"}})
	wantRequest{
		method: "PATCH", mode: "studio", path: "/studio/proxy/rest/v1/notes?slug=eq.a",
		header: map[string]string{"Prefer": "return=representation"}, body: `{"text":"new"}`,
	}.check(t, up.only(t))
	if string(out["record"]) != `{"slug":"a","text":"new"}` {
		t.Errorf("record = %s", out["record"])
	}
	msg := rig.fails(t, "update_record", args{"model": "note", "id": "zzz", "values": args{"text": "x"}})
	if !strings.Contains(msg, "no record with that id") {
		t.Errorf("0 rows must be an error, got %q", msg)
	}
}

func TestUpdateRecordOnADraftsModelSavesADraft(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{}`)
	rig := newRig(t, "editor", up, nil)
	out := rig.ok(t, "update_record", args{"model": "post", "id": "p1", "values": args{"title": "T2"}})
	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/rpc/create_draft",
		header: map[string]string{"Content-Profile": "supatype"},
		body:   `{"model_table":"posts","record_id":"p1","data":{"title":"T2"}}`,
	}.check(t, up.only(t))
	if string(out["status"]) != `"draft"` || !strings.Contains(string(out["note"]), "live record is unchanged") {
		t.Errorf("output = %s", out)
	}
}

func TestDeleteRecord(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"slug":"a"}]`)
	rig := newRig(t, "editor", up, nil)
	rig.ok(t, "delete_record", args{"model": "note", "id": "a"})
	wantRequest{
		method: "DELETE", mode: "studio", path: "/studio/proxy/rest/v1/notes?slug=eq.a",
		header: map[string]string{"Prefer": "return=representation"},
	}.check(t, up.only(t))
	msg := rig.fails(t, "delete_record", args{"model": "note", "id": "zzz"})
	if !strings.Contains(msg, "no record with that id") {
		t.Errorf("0 rows must be an error, got %q", msg)
	}
}

func TestActingModeOnWrites(t *testing.T) {
	cases := []struct {
		name     string
		elevated any
		want     string
	}{{"default is Studio mode", nil, "studio"}, {"asked for studio", false, "studio"}, {"asked for elevated", true, "elevated"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := (&fakeUpstream{}).reply(200, `[{"slug":"a"}]`)
			in := args{"model": "note", "id": "a"}
			if c.elevated != nil {
				in["elevated"] = c.elevated
			}
			newRig(t, "admin", up, nil).ok(t, "delete_record", in)
			if got := up.only(t).ActingMode; got != c.want {
				t.Errorf("acting mode = %q, want %q", got, c.want)
			}
		})
	}
}

func TestEditorCannotElevateAnyDataTool(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "editor", up, nil)
	for _, tool := range dataToolNames {
		in := argsFor(tool, "post")
		in["elevated"] = true
		msg := rig.fails(t, tool, in)
		if !strings.Contains(msg, "elevatedSql") {
			t.Errorf("%s: message %q", tool, msg)
		}
	}
	if up.count() != 0 {
		t.Fatal("a refused elevation reached the gateway")
	}
}

func TestUpstreamFailureReachesTheAgentWithoutTheToken(t *testing.T) {
	long := `{"message":"permission denied for table posts","detail":"` + strings.Repeat("x", 5000) + `"}`
	up := (&fakeUpstream{}).reply(403, long).reply(409, `{"message":"echoed `+testToken+`"}`)
	rig := newRig(t, "editor", up, nil)

	msg := rig.fails(t, "get_record", args{"model": "note", "id": "a"})
	if !strings.Contains(msg, "403") || !strings.Contains(msg, "permission denied for table posts") {
		t.Errorf("message = %q", msg)
	}
	if len(msg) > 2300 {
		t.Errorf("message is %d bytes, want the body trimmed to about 2 KB", len(msg))
	}
	msg = rig.fails(t, "get_record", args{"model": "note", "id": "a"})
	if strings.Contains(msg, testToken) || !strings.Contains(msg, "409") {
		t.Errorf("message = %q", msg)
	}
}

func TestRowsThatAreNotAnArrayAreAToolError(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{"not":"an array"}`)
	newRig(t, "editor", up, nil).fails(t, "get_record", args{"model": "note", "id": "a"})
}
