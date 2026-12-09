package studiobootstrap

import (
	"context"
	"encoding/json"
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
		"todo": {Owners: []string{"created_by"}, Key: "id", Keys: []string{"id"}, KeyGenerated: true, Managed: []string{"created_at", "ref", "stamped_at", "updated_at"}},
		// A key the caller types is not database-filled; the declared created_at is not added twice.
		"Page":    {Key: "slug", Keys: []string{"slug"}, Managed: []string{"created_at", "updated_at"}},
		"Profile": {Owners: []string{"id"}, Key: "id", Keys: []string{"id"}},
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

func TestSnapshotReadersAnswerNotKnownWithoutADatabase(t *testing.T) {
	writeProtection.reset()
	databaseGuard.reset()
	t.Cleanup(writeProtection.reset)
	t.Cleanup(databaseGuard.reset)

	if got, ok := WriteProtection(context.Background(), nil); ok || got != nil {
		t.Errorf("WriteProtection = %v, %v; want nothing and not known", got, ok)
	}
	if guards, ok := DatabaseGuardsStudioWrites(context.Background(), nil); ok || guards {
		t.Errorf("DatabaseGuardsStudioWrites = %v, %v; want false and not known", guards, ok)
	}
}

func TestAnOwnerRuleThatIsNotAnObjectNamesNoColumn(t *testing.T) {
	var into []string
	collectOwners([]byte(`"owner"`), &into)
	collectOwners([]byte(`{"type":"any","rules":["owner",{"type":"owner","field":"a"}]}`), &into)
	if !reflect.DeepEqual(into, []string{"a"}) {
		t.Fatalf("got %v, want only the well-formed rule's column", into)
	}
}

func TestOnlyDateColumnsThatDefaultToNowAreNowTimestamps(t *testing.T) {
	now := json.RawMessage(`{"kind":"now"}`)
	cases := []struct {
		field protectionField
		want  bool
	}{
		{protectionField{Kind: "datetime", Default: now}, true},
		{protectionField{Kind: "date", Default: now}, true},
		{protectionField{Kind: "timestamp", Default: now}, true},
		{protectionField{Kind: "datetime"}, false},
		{protectionField{Kind: "text", Default: now}, false},
	}
	for _, c := range cases {
		if got := isNowTimestamp(c.field); got != c.want {
			t.Errorf("%s with default %s: got %v, want %v", c.field.Kind, c.field.Default, got, c.want)
		}
	}
}

// A model keyed on several fields lists them all, in the same order on every fill, and has no
// single Key for a reader to take by mistake.
const compositeAST = `{"models":[
	{"name":"Membership","fields":{
		"seat":{"kind":"integer","primaryKey":true},
		"org":{"kind":"text","primaryKey":true},
		"zone":{"kind":"text","primaryKey":true},
		"role":{"kind":"text"}}},
	{"name":"Slot","fields":{
		"b":{"kind":"serial","primaryKey":true},
		"a":{"kind":"uuid","primaryKey":true,"default":{"kind":"genRandomUuid"}}}},
	{"name":"Half","fields":{
		"a":{"kind":"uuid","primaryKey":true,"default":{"kind":"genRandomUuid"}},
		"b":{"kind":"text","primaryKey":true}}}
]}`

func TestWriteProtectionOfACompositeKeyIsDeterministic(t *testing.T) {
	want := map[string]TableProtection{
		"Membership": {Keys: []string{"org", "seat", "zone"}},
		"Slot":       {Keys: []string{"a", "b"}, KeyGenerated: true},
		"Half":       {Keys: []string{"a", "b"}},
	}
	for i := 0; i < 50; i++ {
		got, err := writeProtectionFromAST([]byte(compositeAST))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("fill %d: got %+v\nwant %+v", i, got, want)
		}
	}
}

func TestKeyColumnsPrefersKeysAndFallsBackToKey(t *testing.T) {
	cases := map[string]struct {
		p    TableProtection
		want []string
	}{
		"several":  {TableProtection{Keys: []string{"a", "b"}}, []string{"a", "b"}},
		"one":      {TableProtection{Key: "id", Keys: []string{"id"}}, []string{"id"}},
		"key only": {TableProtection{Key: "id"}, []string{"id"}},
		"none":     {TableProtection{}, nil},
	}
	for name, c := range cases {
		if got := c.p.KeyColumns(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}
