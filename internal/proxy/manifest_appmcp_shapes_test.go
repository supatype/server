package proxy

import (
	"reflect"
	"testing"
)

const shapesAdminConfig = `{
  "models": [{
    "name": "Page", "tableName": "page",
    "fields": [
      {"name": "title", "widget": "text"},
      {"name": "body", "widget": "richtext", "options": {"blockTypes": [
        {"name": "callout", "fields": [{"name": "text", "widget": "text"}]},
        {"name": "columns", "fields": [
          {"name": "heading", "widget": "text"},
          {"name": "items", "widget": "blocks", "options": {"blockTypes": [{"name": "card", "fields": []}]}}
        ]}
      ]}},
      {"name": "sections", "widget": "blocks", "options": {"blockTypes": [{"name": "hero", "fields": []}]}},
      {"name": "notes", "widget": "richtext"}
    ]
  }],
  "globals": [{"name": "Site", "tableName": "site", "fields": [{"name": "footer", "widget": "richtext"}]}]
}`

func pageModel() AppMCPModel {
	return AppMCPModel{Model: "Page", Table: "page", Fields: []AppMCPField{
		{Name: "title", Type: "text"},
		{Name: "body", Type: "jsonb"},
		{Name: "sections", Type: "jsonb"},
		{Name: "notes", Type: "text"},
	}}
}

func TestWithFieldShapesFillsRichTextAndBlocks(t *testing.T) {
	got := WithFieldShapes([]AppMCPModel{pageModel()}, []byte(shapesAdminConfig))[0].Fields
	body, sections := got[1], got[2]
	wantBody := []AppMCPBlock{
		{Name: "callout"},
		{Name: "columns", Nested: []AppMCPNestedField{{Name: "items", Kind: FieldKindBlocks, Blocks: []AppMCPBlock{{Name: "card"}}}}},
	}
	if body.Kind != FieldKindRichText || !reflect.DeepEqual(body.Blocks, wantBody) {
		t.Errorf("body = %+v, want rich text with %+v", body, wantBody)
	}
	if sections.Kind != FieldKindBlocks || !reflect.DeepEqual(sections.Blocks, []AppMCPBlock{{Name: "hero"}}) {
		t.Errorf("sections = %+v, want blocks with hero", sections)
	}
}

// A field is described by its admin entry only when it is a json column: a plain text field the
// admin config calls rich text keeps its plain string, and a field with no entry is untouched.
func TestWithFieldShapesLeavesOtherFieldsAlone(t *testing.T) {
	got := WithFieldShapes([]AppMCPModel{pageModel()}, []byte(shapesAdminConfig))[0].Fields
	if got[0].Kind != "" || got[3].Kind != "" {
		t.Errorf("title and a text-typed notes field must have no kind: %+v %+v", got[0], got[3])
	}
}

func TestWithFieldShapesWithoutAdminInfoChangesNothing(t *testing.T) {
	models := []AppMCPModel{pageModel()}
	for name, cfg := range map[string]string{"empty": "", "not json": "{", "other table": `{"models":[{"tableName":"other","fields":[]}]}`} {
		if got := WithFieldShapes(models, []byte(cfg)); !reflect.DeepEqual(got, models) {
			t.Errorf("%s: models changed: %+v", name, got)
		}
	}
}

func TestWithFieldShapesReadsGlobalsAndDoesNotChangeItsInput(t *testing.T) {
	site := AppMCPModel{Model: "Site", Table: "site", Fields: []AppMCPField{{Name: "footer", Type: "jsonb"}}}
	got := WithFieldShapes([]AppMCPModel{site}, []byte(shapesAdminConfig))
	if got[0].Fields[0].Kind != FieldKindRichText {
		t.Errorf("a global's rich text field has no kind: %+v", got[0].Fields[0])
	}
	if site.Fields[0].Kind != "" {
		t.Error("the live manifest's field was written to")
	}
}

const localisedAdminConfig = `{
  "localization": {"locales": ["en", "de"], "defaultLocale": "en"},
  "models": [{"tableName": "page", "fields": [
    {"name": "body", "widget": "richtext", "localized": true, "options": {"blockTypes": [
      {"name": "columns", "fields": [{"name": "items", "widget": "blocks", "localized": true, "options": {"blockTypes": [{"name": "card", "fields": []}]}}]}
    ]}},
    {"name": "sections", "widget": "blocks", "localized": false, "options": {"blockTypes": [{"name": "hero", "fields": []}]}}
  ]}]
}`

func TestWithFieldShapesCarriesLocalisation(t *testing.T) {
	got := WithFieldShapes([]AppMCPModel{pageModel()}, []byte(localisedAdminConfig))[0].Fields
	body, sections := got[1], got[2]
	if !body.Localized || !reflect.DeepEqual(body.Locales, []string{"en", "de"}) {
		t.Errorf("body = %+v, want localised in en and de", body)
	}
	if n := body.Blocks[0].Nested[0]; !n.Localized || !reflect.DeepEqual(n.Locales, []string{"en", "de"}) {
		t.Errorf("nested items = %+v, want localised in en and de", n)
	}
	if sections.Localized || sections.Locales != nil {
		t.Errorf("sections = %+v, want not localised", sections)
	}
}

// The cache serves the parsed config until the body changes, and then reads the new one.
func TestFieldShapeCacheFollowsTheConfigBody(t *testing.T) {
	var c FieldShapeCache
	models := []AppMCPModel{pageModel()}
	if got := c.Apply(models, []byte(shapesAdminConfig))[0].Fields[1]; got.Localized {
		t.Fatalf("first config is not localised: %+v", got)
	}
	if got := c.Apply(models, []byte(localisedAdminConfig))[0].Fields[1]; !got.Localized {
		t.Fatalf("a changed config must be read again: %+v", got)
	}
	if got := c.Apply(models, nil); !reflect.DeepEqual(got, models) {
		t.Fatalf("no config leaves the models as they were: %+v", got)
	}
}

// A config nested deeper than the schema allows stops at maxShapeDepth: the fourth level of blocks
// is named but its block types are not followed.
func TestWithFieldShapesStopsAtTheDepthLimit(t *testing.T) {
	level := func(inner string) string {
		return `{"name": "b", "fields": [{"name": "items", "widget": "blocks", "options": {"blockTypes": [` + inner + `]}}]}`
	}
	cfg := `{"models": [{"tableName": "page", "fields": [
	  {"name": "sections", "widget": "blocks", "options": {"blockTypes": [` + level(level(level(`{"name": "deep", "fields": []}`))) + `]}}
	]}]}`
	got := WithFieldShapes([]AppMCPModel{pageModel()}, []byte(cfg))[0].Fields[2]
	third := got.Blocks[0].Nested[0].Blocks[0].Nested[0]
	if third.Blocks == nil {
		t.Fatalf("level three must still list its block types: %+v", third)
	}
	if fourth := third.Blocks[0].Nested[0]; fourth.Blocks != nil {
		t.Errorf("level four must not be followed: %+v", fourth)
	}
}
