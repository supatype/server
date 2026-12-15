package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

const appMCPManifestJSON = `{
  "schema": "public",
  "mcp_app": {
    "enabled": true,
    "name": "Acme Tasks",
    "instructions": "Manage tasks.",
    "consent_url": "https://app.acme.com/oauth/consent",
    "dynamic_registration": false,
    "disabled_operations": {"Task": ["delete"], "Note": "all"},
    "models": [{
      "model": "Task", "schema": "public", "table": "task", "description": "A to-do",
      "tool_prefix": "task", "operations": ["read", "create", "delete"], "key": ["id"],
      "fields": [
        {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
        {"name": "status", "type": "text", "readable": true, "writable": true, "required": true, "enum": ["open", "done"], "description": "open or done"}
      ],
      "confirm_delete": true, "versions": false
    }]
  }
}`

func TestTheManifestReadsMCPApp(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(appMCPManifestJSON), &m); err != nil {
		t.Fatal(err)
	}
	app := m.MCPApp
	if app == nil || !app.Enabled || app.Name != "Acme Tasks" || app.ConsentURL == "" {
		t.Fatalf("mcp_app: %+v", app)
	}
	if app.DynamicRegistration == nil || *app.DynamicRegistration {
		t.Errorf("dynamic_registration: %v, want false", app.DynamicRegistration)
	}
	task, ok := app.ModelForTable("public", "task")
	if !ok || task.Model != "Task" || len(task.Fields) != 2 || task.Fields[1].Enum[1] != "done" {
		t.Fatalf("Task: %+v", task)
	}
	if !app.Allows(task, "read") || !app.Allows(task, "create") {
		t.Errorf("read and create are on")
	}
	if app.Allows(task, "delete") {
		t.Errorf("delete is switched off at runtime")
	}
	if app.Allows(task, "update") {
		t.Errorf("update was never declared")
	}
	if !app.Disabled("Note", "read") {
		t.Errorf("\"all\" switches every operation off")
	}
	if _, ok := app.ModelForTable("private", "task"); ok {
		t.Errorf("a table in another schema is not the model")
	}
}

func TestAManifestWithoutMCPAppIsOff(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(`{"schema":"public"}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.MCPApp != nil {
		t.Errorf("absent mcp_app read as %+v", m.MCPApp)
	}
}

// A switch the gateway cannot read is read as everything off, never as nothing off, and never fails
// the manifest, which carries every other route of the project.
func TestAnUnreadableRuntimeSwitchReadsAsOff(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(`{"mcp_app":{"enabled":true,"disabled_operations":{"Task":42,"*":"nonsense"}}}`), &m); err != nil {
		t.Fatal(err)
	}
	if !m.MCPApp.Disabled("Task", "read") || !m.MCPApp.Disabled("Other", "read") {
		t.Errorf("an unreadable switch left operations on")
	}
}

func TestServedDropsSwitchedOffOperationsAndEmptyModels(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(appMCPManifestJSON), &m); err != nil {
		t.Fatal(err)
	}
	served := m.MCPApp.Served()
	if len(served) != 1 || len(served[0].Operations) != 2 || served[0].Operations[0] != "read" || served[0].Operations[1] != "create" {
		t.Errorf("served: %+v", served)
	}
	if len(m.MCPApp.Models[0].Operations) != 3 {
		t.Errorf("serving changed the manifest")
	}
}

func TestCloneAndMergeCarryMCPApp(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(appMCPManifestJSON), &m); err != nil {
		t.Fatal(err)
	}
	clone := CloneRouteManifest(&m)
	clone.MCPApp.Models[0].Operations[0] = "changed"
	clone.MCPApp.Models[0].Fields[0].Name = "changed"
	if m.MCPApp.Models[0].Operations[0] != "read" || m.MCPApp.Models[0].Fields[0].Name != "id" {
		t.Errorf("the clone shares memory with the original")
	}
	base := &RouteManifest{Schema: "public"}
	MergeRouteManifest(base, &m)
	if base.MCPApp == nil || !base.MCPApp.Enabled {
		t.Errorf("the overlay's mcp_app was not merged")
	}
	MergeRouteManifest(base, &RouteManifest{})
	if base.MCPApp == nil {
		t.Errorf("an overlay that says nothing removed it")
	}
	MergeRouteManifest(base, &RouteManifest{MCPApp: &AppMCP{Enabled: false}})
	if base.MCPApp.Enabled || len(base.MCPApp.Models) != 0 {
		t.Errorf("a later push did not replace the exposure wholesale: %+v", base.MCPApp)
	}
}

func TestMCPAppRoundTrips(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(appMCPManifestJSON), &m); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	var back RouteManifest
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if !back.MCPApp.Disabled("Note", "read") || back.MCPApp.Disabled("Task", "read") || !back.MCPApp.Disabled("Task", "delete") {
		t.Errorf("the switch did not survive a round trip: %s", out)
	}
}

func TestDynamicRegistrationDefaultsOnWhenAnEntryOmitsIt(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(`{"mcp_app":{"enabled":true,"models":[]}}`), &m); err != nil {
		t.Fatal(err)
	}
	if !m.MCPApp.DynamicRegistrationEnabled() {
		t.Error("an absent dynamic_registration must read as the default, true")
	}
	off := false
	m.MCPApp.DynamicRegistration = &off
	if m.MCPApp.DynamicRegistrationEnabled() {
		t.Error("an explicit false dynamic_registration must read as off")
	}
	var absent AppMCP
	if !absent.DynamicRegistrationEnabled() {
		t.Error("an absent entry must read as the default, true")
	}
}

func TestMCPAppLimitsAreReadAndAnsweredWithTheModels(t *testing.T) {
	var m RouteManifest
	src := `{"mcp_app":{"enabled":true,"models":[],"limits":{"per_user_in_flight":3,"per_project_in_flight":9}}}`
	if err := json.Unmarshal([]byte(src), &m); err != nil {
		t.Fatal(err)
	}
	l := m.MCPApp.Limits
	if l == nil || l.PerUserInFlight != 3 || l.PerUserPerMinute != 0 || l.PerProjectInFlight != 9 {
		t.Fatalf("limits = %+v", l)
	}
	out, _ := json.Marshal(m.MCPApp.ModelsAnswer(true))
	if !strings.Contains(string(out), `"limits":{"per_user_in_flight":3,"per_project_in_flight":9}`) {
		t.Errorf("the models answer does not carry the limits: %s", out)
	}
	m.MCPApp.Limits = nil
	out, _ = json.Marshal(m.MCPApp.ModelsAnswer(true))
	if strings.Contains(string(out), "limits") {
		t.Errorf("an app with no limits answers a limits key: %s", out)
	}
}
