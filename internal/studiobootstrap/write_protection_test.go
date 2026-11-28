package studiobootstrap

import (
	"reflect"
	"testing"
)

const protectionAST = `{"models":[
	{"name":"Todo","annotations":{"db":{"tableName":"todo"},"platform":{"access":{"create":
		{"type":"any","rules":[{"type":"role","roles":["admin"]},{"type":"owner","field":"created_by"}]}}}},
	 "options":{"timestamps":true},
	 "fields":{
		"id":{"kind":"uuid","primaryKey":true,"default":{"kind":"genRandomUuid"}},
		"created_by":{"kind":"uuid","annotations":{"db":{"authUserId":true}}},
		"assignee":{"kind":"uuid","annotations":{"db":{"authUserId":true}}},
		"reviewer":{"kind":"uuid"},
		"stamped_at":{"kind":"datetime","default":{"kind":"now"}},
		"ref":{"kind":"text","annotations":{"db":{"serverGenerated":true}}},
		"due":{"kind":"datetime"},
		"title":{"kind":"text"}}},
	{"name":"Page","fields":{"slug":{"kind":"slug","primaryKey":true},"created_at":{"kind":"datetime","default":{"kind":"now"}}},
	 "options":{"timestamps":true}},
	{"name":"Profile","annotations":{"platform":{"access":{"create":{"type":"owner","field":"id"}}}},
	 "fields":{"id":{"kind":"uuid","primaryKey":true,"annotations":{"db":{"authUserId":true}}}}}
]}`

func TestWriteProtectionFromAST(t *testing.T) {
	got, err := writeProtectionFromAST([]byte(protectionAST))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]TableProtection{
		// assignee is an auth user id no owner rule names, and reviewer is no auth user id: both stay editable.
		"todo": {Owners: []string{"created_by"}, Key: "id", KeyGenerated: true, Managed: []string{"created_at", "ref", "stamped_at", "updated_at"}},
		// A key the caller types is not database-filled; the declared created_at is not added twice.
		"Page":    {Key: "slug", Managed: []string{"created_at", "updated_at"}},
		"Profile": {Owners: []string{"id"}, Key: "id"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestWriteProtectionFromAnUnreadableAST(t *testing.T) {
	if _, err := writeProtectionFromAST([]byte(`{"models":"no"}`)); err == nil {
		t.Fatal("an unreadable AST was classified")
	}
}

func TestOwnerColumnsNeedAnAuthUserIdAndAnOwnerRule(t *testing.T) {
	fields := map[string]protectionField{"a": {}, "b": {}}
	a := fields["a"]
	a.Annotations.DB.AuthUserID = true
	fields["a"] = a
	rule := []byte(`{"type":"all","rules":[{"type":"owner","field":"a"},{"type":"owner","field":"b"},{"type":"owner","field":"a"}]}`)
	if got := ownerColumns(rule, fields); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("got %v, want a alone", got)
	}
	if got := ownerColumns(nil, fields); got != nil {
		t.Fatalf("no rule named %v", got)
	}
}

func TestDatabaseGuardFromAST(t *testing.T) {
	cases := map[string]struct {
		ast  string
		want bool
	}{
		"marked":       {`{"models":[],"studioWriteGuard":"database"}`, true},
		"unmarked":     {`{"models":[]}`, false},
		"other value":  {`{"models":[],"studioWriteGuard":"proxy"}`, false},
		"not a string": {`{"models":[],"studioWriteGuard":true}`, false},
	}
	for name, c := range cases {
		got, err := databaseGuardFromAST([]byte(c.ast))
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", name, got, err, c.want)
		}
	}
	if _, err := databaseGuardFromAST([]byte(`not json`)); err == nil {
		t.Error("an unreadable snapshot was read")
	}
}
