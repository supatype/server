package mcpserver

import "testing"

// Anthropic's connectors directory rejects a tool with no title, and clients differ on whether they
// read the tool's own title or the one in its annotations, so every tool states the same one in both.
func TestEveryToolHasATitleStatedInBothPlaces(t *testing.T) {
	want := map[string]string{
		"list_models":    "List models",
		"describe_model": "Describe a model",
		"list_records":   "List records",
		"get_record":     "Get a record",
		"create_record":  "Create a record",
		"update_record":  "Update a record",
		"delete_record":  "Delete a record",
		"list_versions":  "List versions",
		"save_draft":     "Save a draft",
		"publish":        "Publish a record",
		"unpublish":      "Unpublish a record",
		"preview_link":   "Create a preview link",
	}
	tools := listedTools(t, "admin")
	if len(tools) != len(toolSpecs) {
		t.Fatalf("an admin sees %d tools, the service offers %d", len(tools), len(toolSpecs))
	}
	for name, tool := range tools {
		if tool.Title == "" {
			t.Errorf("%s has no title", name)
		}
		if tool.Annotations == nil || tool.Annotations.Title != tool.Title {
			t.Errorf("%s annotations title = %v, want %q", name, tool.Annotations, tool.Title)
		}
		if want[name] != tool.Title {
			t.Errorf("%s title = %q, want %q", name, tool.Title, want[name])
		}
	}
}
