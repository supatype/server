package appmcp

import (
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Anthropic's connectors directory rejects a tool with no title, and clients differ on whether they
// read the tool's own title or the one in its annotations, so every tool states the same one in both.
// The golden comparison pins the exact words; this one fails a tool added without a title at all.
func TestEveryToolHasATitleStatedInBothPlaces(t *testing.T) {
	_, bulk := bulkRig(t)
	lists := map[string]map[string]*sdk.Tool{
		"the monorepo manifest": toolNames(t, toolsRig(t, nil).connect(t, token(t, "u1", nil))),
		"a bulk upsert model":   toolNames(t, bulk),
	}
	for source, tools := range lists {
		if len(tools) == 0 {
			t.Fatalf("%s serves no tools", source)
		}
		for name, tool := range tools {
			if tool.Title == "" {
				t.Errorf("%s: %s has no title", source, name)
			}
			if tool.Annotations == nil || tool.Annotations.Title != tool.Title {
				t.Errorf("%s: %s annotations title = %v, want %q", source, name, tool.Annotations, tool.Title)
			}
		}
	}
}
