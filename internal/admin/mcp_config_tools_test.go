package admin

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// toolsRig is the config rig with two custom tools declared beside the models.
func toolsRig(t *testing.T) *mcpRig {
	t.Helper()
	r := newMCPRig(t)
	r.app.Tools = []proxy.AppMCPTool{
		{Name: "summarise_week", Description: "Summarise the week", ReadOnly: true, MaxOutputBytes: 1024,
			Backing: proxy.AppMCPToolBacking{Kind: proxy.ToolBackingFunction, Function: "summarise-week"}},
		{Name: "entity_impact", Description: "Impact", ReadOnly: true,
			Backing: proxy.AppMCPToolBacking{Kind: proxy.ToolBackingSQL, Function: "supatype_mcp.entity_impact"}},
	}
	return r
}

func TestMCPConfigReportsTheDeclaredTools(t *testing.T) {
	r := toolsRig(t)
	code, body := r.call(http.MethodGet, "")
	tools, _ := body["tools"].([]any)
	if code != http.StatusOK || len(tools) != 2 {
		t.Fatalf("status %d tools %v", code, body["tools"])
	}
	first := tools[0].(map[string]any)
	if first["name"] != "summarise_week" || first["read_only"] != true {
		t.Errorf("first tool = %v", first)
	}
	if _, leaks := first["backing"]; leaks {
		t.Errorf("Studio is shown what runs the tool: %v", first)
	}
	r.app = nil
	if _, body := r.call(http.MethodGet, ""); len(body["tools"].([]any)) != 0 {
		t.Errorf("an app with no section reports tools: %v", body["tools"])
	}
}

func TestAToolNameIsASwitchKeyWithAll(t *testing.T) {
	r := toolsRig(t)
	code, body := r.call(http.MethodPatch, `{"disabled_operations":{"entity_impact":"all","Task":["delete"]}}`)
	d, _ := body["disabled_operations"].(map[string]any)
	if code != http.StatusOK || d["entity_impact"] != "all" || len(d["Task"].([]any)) != 1 {
		t.Fatalf("status %d %v", code, body)
	}
	_, got := r.call(http.MethodGet, "")
	if got["disabled_operations"].(map[string]any)["entity_impact"] != "all" {
		t.Errorf("get after patch = %v", got["disabled_operations"])
	}
}

func TestAToolSwitchRefusals(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"a list of operations": {`{"disabled_operations":{"entity_impact":["read"]}}`, `tool "entity_impact" can only be switched off as a whole`},
		"an undeclared tool":   {`{"disabled_operations":{"ghost_tool":"all"}}`, `model "ghost_tool" is not exposed`},
	}
	for name, c := range cases {
		r := toolsRig(t)
		code, body := r.call(http.MethodPatch, c.body)
		msg, _ := body["error"].(string)
		if code != http.StatusBadRequest || !strings.Contains(msg, c.want) {
			t.Errorf("%s: status %d %q, want 400 containing %q", name, code, msg, c.want)
		}
	}
}

func TestAToolTheSchemaDroppedIsNotReportedAsSwitched(t *testing.T) {
	r := toolsRig(t)
	if code, _ := r.call(http.MethodPatch, `{"disabled_operations":{"entity_impact":"all"}}`); code != http.StatusOK {
		t.Fatal(code)
	}
	r.app.Tools = r.app.Tools[:1]
	_, body := r.call(http.MethodGet, "")
	if d := body["disabled_operations"].(map[string]any); len(d) != 0 {
		t.Errorf("disabled_operations = %v, want {} once the tool is gone from the schema", d)
	}
}
