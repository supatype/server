package appmcp

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func shapeStr(s string) *string { return &s }

func enumNames(t *testing.T, v any) []string {
	t.Helper()
	var out []string
	for _, n := range v.([]any) {
		out = append(out, n.(string))
	}
	return out
}

var columnsBlocks = []Block{
	{Name: "hero"},
	{Name: "columns", Nested: []NestedField{{Name: "items", Kind: KindBlocks, Blocks: []Block{{Name: "card"}, {Name: "quote"}}}}},
}

func TestFieldSchemaRichTextWithBlocks(t *testing.T) {
	s := fieldSchema(Field{Name: "body", Type: "jsonb", Kind: KindRichText, Blocks: columnsBlocks, Description: shapeStr("The article")})
	root := asMap(t, asMap(t, s["properties"])["root"])
	if s["type"] != "object" || !slices.Contains(s["required"].([]string), "root") {
		t.Fatalf("a rich text field is an object with a root: %v", s)
	}
	children := asMap(t, asMap(t, root["properties"])["children"])
	any0 := asMap(t, children["items"])["anyOf"].([]any)
	node := asMap(t, any0[0])
	props := asMap(t, node["properties"])
	if got := asMap(t, props["type"])["enum"].([]any)[0]; got != "supatype-block" {
		t.Fatalf("a block node is typed supatype-block, got %v", got)
	}
	entry := asMap(t, asMap(t, props["block"])["properties"])
	if got := enumNames(t, asMap(t, entry["type"])["enum"]); !slices.Equal(got, []string{"hero", "columns"}) {
		t.Fatalf("the block names are enumerated, got %v", got)
	}
	desc := s["description"].(string)
	for _, want := range []string{"The article", "supatype-block", "hero, columns", "in a columns block, data.items", "card, quote"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description lacks %q: %s", want, desc)
		}
	}
	if _, err := json.Marshal(s); err != nil {
		t.Fatalf("the schema must marshal: %v", err)
	}
}

func TestFieldSchemaRichTextWithoutBlocksHasNoBlockNode(t *testing.T) {
	s := fieldSchema(Field{Name: "body", Type: "jsonb", Kind: KindRichText})
	root := asMap(t, asMap(t, s["properties"])["root"])
	children := asMap(t, asMap(t, root["properties"])["children"])
	if _, has := asMap(t, children["items"])["anyOf"]; has {
		t.Fatal("no blocks are allowed, so no block node is offered")
	}
	if strings.Contains(s["description"].(string), "supatype-block") {
		t.Fatalf("the description must not offer blocks: %v", s["description"])
	}
}

func TestFieldSchemaBlocks(t *testing.T) {
	s := fieldSchema(Field{Name: "sections", Type: "jsonb", Kind: KindBlocks, Blocks: columnsBlocks})
	if s["type"] != "array" {
		t.Fatalf("blocks are an array, got %v", s["type"])
	}
	items := asMap(t, s["items"])
	if got := enumNames(t, asMap(t, asMap(t, items["properties"])["type"])["enum"]); !slices.Equal(got, []string{"hero", "columns"}) {
		t.Fatalf("the block names are enumerated, got %v", got)
	}
	rule := asMap(t, items["allOf"].([]any)[0])
	then := asMap(t, asMap(t, asMap(t, rule["then"])["properties"])["data"])
	nested := asMap(t, asMap(t, then["properties"])["items"])
	if nested["type"] != "array" {
		t.Fatalf("the nested blocks field is an array too, got %v", nested)
	}
	if got := enumNames(t, asMap(t, asMap(t, asMap(t, nested["items"])["properties"])["type"])["enum"]); !slices.Equal(got, []string{"card", "quote"}) {
		t.Fatalf("the nested names are their own, got %v", got)
	}
	if !strings.Contains(s["description"].(string), "in a columns block, data.items") {
		t.Fatalf("the nested field is named: %v", s["description"])
	}
}

func TestFieldSchemaWithoutAdminInfoIsAnyValue(t *testing.T) {
	s := fieldSchema(Field{Name: "meta", Type: "jsonb", Description: shapeStr("Free form")})
	if len(s) != 1 || s["description"] != "Free form" {
		t.Fatalf("a json column with no admin info is any value plus its description, got %v", s)
	}
}

// A localised column is stored { "<locale>": value } and the CHECK reads each locale, so the schema
// is an object of per-locale shapes and not the bare array or document.
func TestFieldSchemaLocalisedBlocksIsOneShapePerLocale(t *testing.T) {
	s := fieldSchema(Field{Name: "sections", Type: "jsonb", Kind: KindBlocks, Blocks: columnsBlocks, Localized: true, Locales: []string{"en", "de"}})
	if s["type"] != "object" {
		t.Fatalf("a localised blocks field is an object keyed by locale, got %v", s["type"])
	}
	per := asMap(t, s["additionalProperties"])
	if per["type"] != "array" {
		t.Fatalf("each locale holds the blocks array, got %v", per["type"])
	}
	for _, want := range []string{`"en": value`, `"de": value`, "hero, columns"} {
		if !strings.Contains(s["description"].(string), want) {
			t.Errorf("description lacks %q: %s", want, s["description"])
		}
	}
}

func TestFieldSchemaLocalisedRichTextIsOneDocumentPerLocale(t *testing.T) {
	s := fieldSchema(Field{Name: "body", Type: "jsonb", Kind: KindRichText, Localized: true})
	per := asMap(t, s["additionalProperties"])
	if _, has := asMap(t, per["properties"])["root"]; !has || s["type"] != "object" {
		t.Fatalf("each locale holds a Lexical document: %v", s)
	}
	if _, has := s["properties"]; has {
		t.Fatal("the document must not sit at the top level of a localised field")
	}
}

func TestFieldSchemaLocalisedNestedFieldIsOneShapePerLocale(t *testing.T) {
	blocks := []Block{{Name: "columns", Nested: []NestedField{{Name: "items", Kind: KindBlocks, Localized: true, Locales: []string{"en"}, Blocks: []Block{{Name: "card"}}}}}}
	s := fieldSchema(Field{Name: "sections", Type: "jsonb", Kind: KindBlocks, Blocks: blocks})
	rule := asMap(t, asMap(t, s["items"])["allOf"].([]any)[0])
	data := asMap(t, asMap(t, asMap(t, rule["then"])["properties"])["data"])
	items := asMap(t, asMap(t, data["properties"])["items"])
	if items["type"] != "object" || asMap(t, items["additionalProperties"])["type"] != "array" {
		t.Fatalf("a localised nested field is one array per locale: %v", items)
	}
	if !strings.Contains(s["description"].(string), "localised blocks field") {
		t.Errorf("the description names the nested field as localised: %v", s["description"])
	}
}
