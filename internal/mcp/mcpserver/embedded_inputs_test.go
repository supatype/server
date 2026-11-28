package mcpserver

import (
	"encoding/json"
	"slices"
	"testing"
)

// The inputs share their model and elevated fields through embedded structs. The schema a client
// sees must still list them as plain properties of the tool's input, and a call must still decode
// into them.
func TestEmbeddedInputFieldsAreFlattenedIntoTheSchema(t *testing.T) {
	s := schemaOf[createRecordInput](shapes{"values": objectShape(descValues)})
	for _, name := range []string{"model", "values", "elevated"} {
		if _, ok := s.Properties[name]; !ok {
			t.Errorf("schema has no %q property: %v", name, s.Properties)
		}
	}
	if len(s.Properties) != 3 {
		t.Errorf("properties = %d, want exactly model, values and elevated", len(s.Properties))
	}
	if !slices.Equal(s.Required, []string{"model", "values"}) {
		t.Errorf("required = %v, want [model values]", s.Required)
	}
	if got := s.Properties["elevated"].Description; got == "" {
		t.Error("elevated lost its description")
	}
}

func TestEmbeddedInputFieldsDecodeFromAFlatObject(t *testing.T) {
	var in getRecordInput
	if err := json.Unmarshal([]byte(`{"model":"post","id":"7","elevated":true}`), &in); err != nil {
		t.Fatal(err)
	}
	if in.Model != "post" || in.Elevated == nil || !*in.Elevated {
		t.Fatalf("decoded %+v", in)
	}
}
