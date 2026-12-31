package appmcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// sizedManifest is a project of several models with a field count an app has: six models of twelve
// fields, a few of them with a describe text, every operation on each.
func sizedManifest(t *testing.T) string {
	t.Helper()
	models := make([]Model, 6)
	for i := range models {
		fields := []Field{{Name: "id", Type: "uuid", Readable: true}}
		for j := range 11 {
			f := Field{Name: fmt.Sprintf("field_%d", j), Type: "text", Readable: true, Writable: true}
			if j < 3 {
				d := fmt.Sprintf("What field %d holds", j)
				f.Description = &d
			}
			fields = append(fields, f)
		}
		name := fmt.Sprintf("Model%d", i)
		models[i] = Model{Model: name, Schema: "public", Table: strings.ToLower(name), Description: "Records of " + name,
			Operations: []string{OpRead, OpCreate, OpUpdate, OpDelete}, Key: []string{"id"}, Fields: fields}
	}
	raw, err := json.Marshal(Manifest{Name: "Sized", Models: models})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// maxSizedListBytes is what tools/list of sizedManifest may weigh.
const maxSizedListBytes = 40000

// The operators are said once by each _list tool, on the filter object, and a field's own
// description holds only what is about that field.
func TestToolsListSaysTheFilterOperatorsOncePerTool(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = sizedManifest(t)
	tools := toolNames(t, r.connect(t, token(t, "u1", nil)))
	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("tools/list: %d bytes, %d tools", len(raw), len(tools))
	if len(raw) > maxSizedListBytes {
		t.Errorf("tools/list is %d bytes, over %d", len(raw), maxSizedListBytes)
	}
	operators := strings.Join(mcpserver.FilterOperators(), ", ")
	if got, want := strings.Count(string(raw), operators), 6; got != want {
		t.Errorf("the operator list is said %d times, want %d", got, want)
	}
	filter := schemaOf(t, tools["model0_list"])["properties"].(map[string]any)["filter"].(map[string]any)
	for _, part := range []string{operators, "<operator>.<value>", "eq.value", "in.(a,b)"} {
		if !strings.Contains(filter["description"].(string), part) {
			t.Errorf("the filter description does not say %q: %s", part, filter["description"])
		}
	}
	fields := filter["properties"].(map[string]any)
	if got := fields["field_0"].(map[string]any)["description"]; got != "What field 0 holds" {
		t.Errorf("a described field says %q", got)
	}
	if got, has := fields["field_5"].(map[string]any)["description"]; has {
		t.Errorf("a field with nothing of its own says %q", got)
	}
}
