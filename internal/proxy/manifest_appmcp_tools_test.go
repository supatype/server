package proxy

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// toolsManifest is the monorepo's own fixture, copied beside the app MCP service's tests: the one
// manifest both sides must read the same way.
func toolsManifest(t *testing.T) *AppMCP {
	t.Helper()
	raw, err := os.ReadFile("../mcp/appmcp/testdata/mcp-app-tools-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var app AppMCP
	if err := json.Unmarshal(raw, &app); err != nil {
		t.Fatalf("the monorepo's manifest does not read: %v", err)
	}
	return &app
}

func TestTheManifestReadsCustomTools(t *testing.T) {
	app := toolsManifest(t)
	if len(app.Tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(app.Tools))
	}
	fn, sql := app.Tools[0], app.Tools[1]
	if fn.Name != "summarise_week" || fn.Backing.Kind != ToolBackingFunction || fn.Backing.Function != "summarise-week" ||
		!fn.ReadOnly || fn.Access.Kind != AccessLoggedIn || fn.MaxOutputBytes != 131072 {
		t.Errorf("function tool = %+v", fn)
	}
	if sql.Backing.Kind != ToolBackingSQL || sql.Backing.Function != "supatype_mcp.entity_impact" ||
		len(sql.Backing.Args) != 1 || sql.Backing.Args[0].Name != "entity_id" || sql.Backing.Args[0].Type != "uuid" {
		t.Errorf("sql tool backing = %+v", sql.Backing)
	}
	if !strings.Contains(string(sql.Input), `"required": ["entity_id"]`) && !strings.Contains(string(sql.Input), `"required":["entity_id"]`) {
		t.Errorf("input schema was not kept as written: %s", sql.Input)
	}
}

func TestAToolIsServedUnlessSwitchedOff(t *testing.T) {
	app := toolsManifest(t)
	if _, ok := app.Tool("nope"); ok || app.ToolAllowed("nope") {
		t.Error("a tool the schema does not declare is neither found nor allowed")
	}
	if !app.ToolAllowed("summarise_week") {
		t.Fatal("a declared tool is allowed")
	}
	app.DisabledOperations = map[string]DisabledOps{"summarise_week": {All: true}}
	if app.ToolAllowed("summarise_week") || !app.ToolAllowed("entity_impact") {
		t.Error("a tool name as a switch key turns that tool off and no other")
	}
	if _, ok := app.Tool("summarise_week"); !ok {
		t.Error("Tool still finds a declared tool that is switched off: the caller decides what to answer")
	}
	got := app.ServedTools(true)
	if len(got) != 1 || got[0].Name != "entity_impact" {
		t.Errorf("served = %+v, want only entity_impact", got)
	}
}

func TestTheStarSwitchTurnsEveryToolOffButAListOfOperationsDoesNot(t *testing.T) {
	app := toolsManifest(t)
	app.DisabledOperations = map[string]DisabledOps{"*": {Operations: []string{"delete"}}, "entity_impact": {Operations: []string{"read"}}}
	if got := app.ServedTools(true); len(got) != 2 {
		t.Errorf("operation lists are for models, but %d tools are served, want 2", len(got))
	}
	app.DisabledOperations = map[string]DisabledOps{"*": {All: true}}
	if got := app.ServedTools(true); len(got) != 0 {
		t.Errorf("\"*\": \"all\" leaves %d tools served", len(got))
	}
}

// R5.2 in spirit: a server with no transaction path leaves SQL tools out and changes nothing else.
func TestSQLToolsAreLeftOutWhereTheTransactionPathIsOff(t *testing.T) {
	app := toolsManifest(t)
	got := app.ServedTools(false)
	if len(got) != 1 || got[0].Name != "summarise_week" {
		t.Errorf("served = %+v, want only the function tool", got)
	}
	answer, _ := json.Marshal(app.ModelsAnswer(false))
	if strings.Contains(string(answer), "entity_impact") || !strings.Contains(string(answer), "summarise_week") || !strings.Contains(string(answer), `"Task"`) {
		t.Errorf("answer = %s", answer)
	}
}

func TestTheModelsAnswerCarriesNoBackingAndNoAccess(t *testing.T) {
	answer, _ := json.Marshal(toolsManifest(t).ModelsAnswer(true))
	for _, leak := range []string{"supatype_mcp", "summarise-week", `"backing"`, `"access"`, "logged_in"} {
		if strings.Contains(string(answer), leak) {
			t.Errorf("the MCP is told %q: %s", leak, answer)
		}
	}
}

func TestToolSwitchAndCloneDoNotAlias(t *testing.T) {
	app := toolsManifest(t)
	narrowed := app.Narrowed(map[string]DisabledOps{"entity_impact": {All: true}})
	if narrowed.ToolAllowed("entity_impact") || !app.ToolAllowed("entity_impact") {
		t.Error("Narrowed must switch the copy off and leave the original on")
	}
	narrowed.Tools[0].Name = "changed"
	narrowed.Tools[1].Backing.Args[0].Name = "changed"
	if app.Tools[0].Name == "changed" || app.Tools[1].Backing.Args[0].Name == "changed" {
		t.Error("the copy shares tool memory with the manifest")
	}
}
