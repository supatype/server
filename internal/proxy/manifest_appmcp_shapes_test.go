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
