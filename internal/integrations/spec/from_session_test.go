package spec

import (
	"encoding/json"
	"strings"
	"testing"
)

// stampedSource is a complete source that stamps account_id from the session value of that name.
func stampedSource() Source {
	return Source{
		Model: "M", Integration: "acme", ID: "id",
		Columns: SourceColumns{ID: "c", FromSession: map[string]string{"owner_account": "account_id"}},
		Map:     map[string]string{"x": "y"},
	}
}

func TestAFromSessionColumnRoundTripsThroughJSON(t *testing.T) {
	raw := `{"model":"M","integration":"acme","id":"id","columns":{"id":"c","fromSession":{"owner_account":"account_id"}},` +
		`"save":[],"remove":[],"map":{"x":"y"},` +
		`"children":[{"path":"items","table":"kids","parentColumn":"p","id":"id","columns":{"id":"c","fromSession":{"owner_account":"account_id"}},"map":{}}]}`
	var src Source
	if err := json.Unmarshal([]byte(raw), &src); err != nil {
		t.Fatal(err)
	}
	if src.Columns.FromSession["owner_account"] != "account_id" || src.Children[0].Columns.FromSession["owner_account"] != "account_id" {
		t.Errorf("fromSession was not read: %+v", src)
	}
	out, err := json.Marshal(SourceColumns{ID: "c"})
	if err != nil || strings.Contains(string(out), "fromSession") {
		t.Errorf("an empty fromSession should be left out: %s (%v)", out, err)
	}
}

func TestSourceValidateRefusesAnEmptyFromSessionName(t *testing.T) {
	cases := map[string]func(*Source){
		"source.columns.fromSession: a column name is empty":                   func(s *Source) { s.Columns.FromSession = map[string]string{"": "account_id"} },
		`source.columns.fromSession: column "owner_account" has no value name`: func(s *Source) { s.Columns.FromSession = map[string]string{"owner_account": ""} },
		"source.children[0].columns.fromSession: a column name is empty": func(s *Source) {
			s.Children = []Child{{Table: "kids", Columns: ChildColumns{FromSession: map[string]string{"": "a"}}}}
		},
		`source.children[0].columns.fromSession: column "c" has no value name`: func(s *Source) {
			s.Children = []Child{{Table: "kids", Columns: ChildColumns{FromSession: map[string]string{"c": ""}}}}
		},
	}
	for want, mutate := range cases {
		src := stampedSource()
		mutate(&src)
		err := src.Validate("t")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	if err := stampedSource().Validate("t"); err != nil {
		t.Errorf("a named column and value should validate: %v", err)
	}
}

func TestASourceMayOnlyNameValuesTheSessionLookupProduces(t *testing.T) {
	it := withSession(t)
	integrations := map[string]Integration{"acme": it}

	good := stampedSource()
	child := stampedSource()
	child.Columns.FromSession = nil
	child.Children = []Child{{Table: "kids", Columns: ChildColumns{FromSession: map[string]string{"owner_account": "account_id"}}}}
	unknown := stampedSource()
	unknown.Columns.FromSession = map[string]string{"owner_account": "shop_number"}
	unknownChild := child
	unknownChild.Children = []Child{{Table: "kids", Columns: ChildColumns{FromSession: map[string]string{"owner_account": "shop_number"}}}}
	noLookup := mustIntegration(t, sampleIntegration)

	set, errs := FromManifest(integrations, map[string]Source{"good": good, "child": child, "unknown": unknown, "unknownChild": unknownChild}, nil)
	if len(errs) != 2 {
		t.Fatalf("errors = %v, want the two sources naming shop_number", errs)
	}
	for _, e := range errs {
		if !strings.Contains(e.Error(), `"shop_number"`) || !strings.Contains(e.Error(), "connection.session.claims") {
			t.Errorf("the error does not name the value and where it must come from: %v", e)
		}
	}
	if _, ok := set.Sources["good"]; !ok {
		t.Error("a value the lookup produces was refused")
	}
	if _, ok := set.Sources["child"]; !ok {
		t.Error("a child value the lookup produces was refused")
	}

	_, errs = FromManifest(map[string]Integration{"acme": noLookup}, map[string]Source{"good": good}, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "no session lookup") {
		t.Errorf("a source needing a session lookup the integration lacks: %v", errs)
	}
}

func TestCloneOfFromSessionSharesNothing(t *testing.T) {
	src := stampedSource()
	src.Children = []Child{{Table: "kids", Columns: ChildColumns{FromSession: map[string]string{"a": "b"}}}}
	cp := src.Clone()
	cp.Columns.FromSession["owner_account"] = "z"
	cp.Children[0].Columns.FromSession["a"] = "z"
	if src.Columns.FromSession["owner_account"] != "account_id" || src.Children[0].Columns.FromSession["a"] != "b" {
		t.Errorf("a change to the clone reached the original: %+v", src)
	}
}
