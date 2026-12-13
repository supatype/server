package proxy

import (
	"encoding/json"
	"slices"
	"testing"
)

// The models map is read from the JSON `supatype push` writes, and a manifest without it loads as
// "no summary".
func TestTheModelsMap(t *testing.T) {
	var m RouteManifest
	raw := `{"models":{"Post":{"label":"Article","versions":true,"fields":[{"name":"id","type":"uuid","required":true},{"name":"note","type":"text"}]}}}`
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("a manifest with a models map failed to load: %v", err)
	}
	meta, ok := m.Model("Post")
	if !ok || meta.Label != "Article" || !meta.Versions || len(meta.Fields) != 2 || !meta.Fields[0].Required || meta.Fields[1].Required {
		t.Errorf("Post = %+v, %v", meta, ok)
	}
	if _, ok := m.Model("Comment"); ok {
		t.Error("a model the manifest does not record was found")
	}
	var none *RouteManifest
	if _, ok := none.Model("Post"); ok {
		t.Error("nil manifest recorded a model")
	}

	var old RouteManifest
	if err := json.Unmarshal([]byte(`{"tables":{"posts":{"primaryKey":["id"]}}}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Models != nil {
		t.Errorf("a manifest without models has %+v", old.Models)
	}
	// Omit-empty on the way out: nothing new is written for a manifest that has none.
	out, err := json.Marshal(&old)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]json.RawMessage
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if _, has := back["models"]; has {
		t.Errorf("marshalled a models key for a manifest with none: %s", out)
	}
}

func TestCloningAndMergingTheModelsMap(t *testing.T) {
	original := &RouteManifest{Models: map[string]ModelMeta{"Post": {Fields: []ModelField{{Name: "id", Type: "uuid"}}, PrimaryKey: ModelKey{"org", "seat"}}}}
	clone := CloneRouteManifest(original)
	clone.Models["Post"].Fields[0].Name = "changed"
	clone.Models["Post"].PrimaryKey[0] = "changed"
	clone.Models["Other"] = ModelMeta{}
	if original.Models["Post"].Fields[0].Name != "id" || original.Models["Post"].PrimaryKey[0] != "org" || len(original.Models) != 1 {
		t.Error("the clone shares the models map with the original")
	}

	base := &RouteManifest{Models: map[string]ModelMeta{"Gone": {}}}
	MergeRouteManifest(base, &RouteManifest{Models: map[string]ModelMeta{"Post": {}}})
	if _, kept := base.Models["Gone"]; kept || len(base.Models) != 1 {
		t.Errorf("the overlay's models were merged, not taken: %+v", base.Models)
	}
	MergeRouteManifest(base, &RouteManifest{})
	if len(base.Models) != 1 {
		t.Errorf("an overlay with no models cleared them: %+v", base.Models)
	}
}

// A manifest from before the data tools has no table or key for a model: the model name and "id"
// stand in, in one place, so no reader repeats the fallback.
func TestModelTableAndKeyFallbacks(t *testing.T) {
	var m RouteManifest
	raw := `{"models":{"Post":{"table":"posts","primaryKey":"slug","drafts":true},"Tag":{}}}`
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	post, _ := m.Model("Post")
	if !post.Drafts || post.Table != "posts" || !slices.Equal(post.PrimaryKey, ModelKey{"slug"}) {
		t.Errorf("Post = %+v", post)
	}
	tag, _ := m.Model("Tag")
	if got := tag.TableName("Tag"); got != "Tag" {
		t.Errorf("table fallback = %q, want the model name", got)
	}
	if got := tag.KeyColumns(); !slices.Equal(got, []string{"id"}) {
		t.Errorf("key fallback = %q, want id", got)
	}
	if got := post.TableName("Post"); got != "posts" {
		t.Errorf("table = %q", got)
	}
	if got := post.KeyColumns(); !slices.Equal(got, []string{"slug"}) {
		t.Errorf("key = %q", got)
	}
	out, err := json.Marshal(ModelMeta{})
	if err != nil || string(out) != "{}" {
		t.Errorf("an empty ModelMeta marshals to %s, %v", out, err)
	}
}

// A model keyed on several columns records them as an array. One column stays a string on the
// wire, so a manifest written before composite keys reads and writes back unchanged.
func TestModelKeyReadsAndWritesStringOrArray(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
		out  string
	}{
		{`{"primaryKey":"slug"}`, []string{"slug"}, `{"primaryKey":"slug"}`},
		{`{"primaryKey":["org","seat"]}`, []string{"org", "seat"}, `{"primaryKey":["org","seat"]}`},
		{`{"primaryKey":["slug"]}`, []string{"slug"}, `{"primaryKey":"slug"}`},
		{`{"primaryKey":""}`, []string{"id"}, `{}`},
		{`{"primaryKey":null}`, []string{"id"}, `{}`},
		{`{}`, []string{"id"}, `{}`},
	}
	for _, c := range cases {
		var meta ModelMeta
		if err := json.Unmarshal([]byte(c.raw), &meta); err != nil {
			t.Fatalf("%s: %v", c.raw, err)
		}
		if got := meta.KeyColumns(); !slices.Equal(got, c.want) {
			t.Errorf("%s: key columns = %v, want %v", c.raw, got, c.want)
		}
		out, err := json.Marshal(meta)
		if err != nil || string(out) != c.out {
			t.Errorf("%s: marshals to %s, %v, want %s", c.raw, out, err, c.out)
		}
	}
}

func TestModelKeyRefusesOtherShapes(t *testing.T) {
	for _, raw := range []string{`{"primaryKey":3}`, `{"primaryKey":[1]}`, `{"primaryKey":{"a":1}}`} {
		var meta ModelMeta
		if err := json.Unmarshal([]byte(raw), &meta); err == nil {
			t.Errorf("%s was accepted as %v", raw, meta.PrimaryKey)
		}
	}
	// A null reaches UnmarshalJSON when it is called directly, and clears the key.
	k := ModelKey{"a"}
	if err := k.UnmarshalJSON([]byte(" null ")); err != nil || k != nil {
		t.Errorf("null = %v, %v", k, err)
	}
}

// A model's children are read from the models map, in the shape mcp_app carries them, and a clone of the
// manifest shares none of their lists.
func TestTheModelsMapCarriesChildren(t *testing.T) {
	raw := `{"models":{"Interface":{"table":"interface","children":[{"field":"fields","table":"interface_field","schema":"public",
		"foreign_key":["interface_id"],"references":["id"],"ops":["create","update","delete"],"max":20}]}}}`
	m, err := ParseRouteManifestJSON([]byte(raw))
	if err != nil {
		t.Fatalf("a models map with children failed to load: %v", err)
	}
	meta, _ := m.Model("Interface")
	child, ok := (AppMCPModel{Children: meta.Children}).Child("fields")
	if !ok || child.Table != "interface_field" || child.EffectiveMax() != 20 || !slices.Equal(child.ForeignKey, []string{"interface_id"}) ||
		!slices.Equal(child.Ops, []string{"create", "update", "delete"}) {
		t.Fatalf("children = %+v", meta.Children)
	}
	clone := CloneRouteManifest(m)
	clone.Models["Interface"].Children[0].Ops[0] = "changed"
	clone.Models["Interface"].Children[0].ForeignKey[0] = "changed"
	if again, _ := m.Model("Interface"); again.Children[0].Ops[0] != "create" || again.Children[0].ForeignKey[0] != "interface_id" {
		t.Errorf("a clone shares the children's lists with the manifest: %+v", again.Children)
	}
	out, err := json.Marshal(ModelMeta{Table: "x"})
	if err != nil || string(out) != `{"table":"x"}` {
		t.Errorf("a model with no children is written as %s, %v", out, err)
	}
}

// A manifest from before has-one children carries no kind, and a model that keeps no labelled or
// aggregate versions carries neither version key.
func TestManifestReadsChildKindAndVersionOptions(t *testing.T) {
	raw := `{"models":{"Interface":{"table":"interface","versions":true,"versions_labels":"semver","versions_include":["detail","fields"],
		"children":[{"field":"detail","kind":"hasOne","table":"detail","foreign_key":["id"],"references":["id"],"ops":["create","update"],"max":1},
		{"field":"fields","table":"interface_field","foreign_key":["interface_id"],"references":["id"],"ops":["create"],"max":50}]}}}`
	var m RouteManifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	iface, _ := m.Model("Interface")
	if iface.VersionsLabels != "semver" || len(iface.VersionsInclude) != 2 || !iface.Versioned() {
		t.Errorf("versions = %q %v", iface.VersionsLabels, iface.VersionsInclude)
	}
	if !iface.Children[0].IsHasOne() || iface.Children[1].IsHasOne() || iface.Children[1].Kind != "" {
		t.Errorf("kinds = %q and %q, want hasOne and an absent kind read as hasMany", iface.Children[0].Kind, iface.Children[1].Kind)
	}
	if (ModelMeta{}).Versioned() || !(ModelMeta{VersionsInclude: []string{"a"}}).Versioned() {
		t.Error("Versioned: none keeps none, and a model that includes children keeps versions")
	}
	clone := CloneRouteManifest(&m)
	clone.Models["Interface"].VersionsInclude[0] = "changed"
	if iface.VersionsInclude[0] != "detail" {
		t.Error("a clone shares its versions_include with the original")
	}
}
