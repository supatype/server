package proxy

import (
	"encoding/json"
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
	original := &RouteManifest{Models: map[string]ModelMeta{"Post": {Fields: []ModelField{{Name: "id", Type: "uuid"}}}}}
	clone := CloneRouteManifest(original)
	clone.Models["Post"].Fields[0].Name = "changed"
	clone.Models["Other"] = ModelMeta{}
	if original.Models["Post"].Fields[0].Name != "id" || len(original.Models) != 1 {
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
	if !post.Drafts || post.Table != "posts" || post.PrimaryKey != "slug" {
		t.Errorf("Post = %+v", post)
	}
	tag, _ := m.Model("Tag")
	if got := tag.TableName("Tag"); got != "Tag" {
		t.Errorf("table fallback = %q, want the model name", got)
	}
	if got := tag.KeyColumn(); got != "id" {
		t.Errorf("key fallback = %q, want id", got)
	}
	if got := post.TableName("Post"); got != "posts" {
		t.Errorf("table = %q", got)
	}
	if got := post.KeyColumn(); got != "slug" {
		t.Errorf("key = %q", got)
	}
	out, err := json.Marshal(ModelMeta{})
	if err != nil || string(out) != "{}" {
		t.Errorf("an empty ModelMeta marshals to %s, %v", out, err)
	}
}
