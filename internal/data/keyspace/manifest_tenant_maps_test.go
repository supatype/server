package keyspace

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// Cloud has no manifest file, so the `tables` map arrives through the tenant config like hooks and
// the cache declaration. Without it a managed tenant's after hooks cannot strip restricted columns
// and previous() has no primary key.

func TestTenantConfigCarriesTheTablesMap(t *testing.T) {
	var tc TenantConfig
	raw := `{"tables":{"posts":{"columns":{"afterChange":"all"},"restrictedColumns":["secret"],"primaryKey":["id"]}}}`
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	base := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(base)

	meta, ok := base.Table("posts")
	if !ok || meta.Columns["afterChange"] != "all" || meta.RestrictedColumns[0] != "secret" || meta.PrimaryKey[0] != "id" {
		t.Fatalf("tables did not reach the manifest: %+v", base.Tables)
	}
}

func TestTheTablesMapIsReplacedWholesale(t *testing.T) {
	base := &proxy.RouteManifest{Tables: map[string]proxy.TableMeta{"drafts": {PrimaryKey: []string{"id"}}}}
	(&TenantConfig{Tables: map[string]proxy.TableMeta{"posts": {PrimaryKey: []string{"id"}}}}).mergeRoutingInto(base)
	if _, stale := base.Tables["drafts"]; stale {
		t.Fatalf("a table the push removed kept its entry: %+v", base.Tables)
	}
}

func TestTenantConfigWithoutTablesLeavesTheFileManifestAlone(t *testing.T) {
	base := &proxy.RouteManifest{Tables: map[string]proxy.TableMeta{"posts": {PrimaryKey: []string{"id"}}}}
	(&TenantConfig{Schema: "public"}).mergeRoutingInto(base)
	if _, ok := base.Tables["posts"]; !ok {
		t.Fatal("an unrelated tenant config dropped the tables map")
	}
}

// Field validators reach a managed pod the same way: cloud has no manifest file, so without this
// a schema's validators never ran on Cloud.
func TestTenantConfigCarriesValidators(t *testing.T) {
	var tc TenantConfig
	raw := `{"validators":{"posts":{"title":{"function":"check-title","timeout":1500}}}}`
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	base := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(base)
	got := base.Validators["posts"]["title"]
	if got.Function != "check-title" || got.TimeoutMs != 1500 {
		t.Fatalf("validators did not reach the manifest: %+v", base.Validators)
	}
}

func TestValidatorsAreReplacedWholesale(t *testing.T) {
	base := &proxy.RouteManifest{Validators: map[string]proxy.TableValidators{"drafts": {"body": {Function: "v"}}}}
	(&TenantConfig{Validators: map[string]proxy.TableValidators{"posts": {"title": {Function: "v"}}}}).mergeRoutingInto(base)
	if _, stale := base.Validators["drafts"]; stale {
		t.Fatalf("a validator the push removed is still applied: %+v", base.Validators)
	}
}

func TestTenantConfigWithoutValidatorsLeavesTheFileManifestAlone(t *testing.T) {
	base := &proxy.RouteManifest{Validators: map[string]proxy.TableValidators{"posts": {"title": {Function: "v"}}}}
	(&TenantConfig{Schema: "public"}).mergeRoutingInto(base)
	if _, ok := base.Validators["posts"]; !ok {
		t.Fatal("an unrelated tenant config dropped the validators")
	}
}

// A model dropped from the schema must stop being described to the MCP service, so the tenant's
// models replace the base map instead of merging into it.
func TestTenantConfigModelsReplaceTheBaseMap(t *testing.T) {
	var tc TenantConfig
	if err := json.Unmarshal([]byte(`{"models":{"Post":{"label":"Article"}}}`), &tc); err != nil {
		t.Fatal(err)
	}
	base := &proxy.RouteManifest{Schema: "public", Models: map[string]proxy.ModelMeta{"Dropped": {Label: "Old"}}}
	tc.mergeRoutingInto(base)

	if _, stale := base.Models["Dropped"]; stale {
		t.Fatalf("a model the push removed kept its entry: %+v", base.Models)
	}
	if got := base.Models["Post"].Label; got != "Article" {
		t.Fatalf("models did not reach the manifest: %+v", base.Models)
	}

	untouched := &proxy.RouteManifest{Schema: "public", Models: map[string]proxy.ModelMeta{"Kept": {Label: "K"}}}
	(&TenantConfig{}).mergeRoutingInto(untouched)
	if _, ok := untouched.Models["Kept"]; !ok {
		t.Fatalf("a tenant config with no models cleared the base models: %+v", untouched.Models)
	}
}

// Cloud has no manifest file, so the app MCP's `mcp_app` entry arrives through the tenant config. A
// tenant config that dropped it left the gateway answering app_mcp_off for a project whose push had
// turned the app MCP on.
func TestTenantConfigCarriesTheAppMCPEntry(t *testing.T) {
	var tc TenantConfig
	raw := `{"mcp_app":{"enabled":true,"name":"Cloud E2E","models":[{"model":"Task","table":"task","operations":["read"],"fields":[]}]}}`
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	base := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(base)

	if base.MCPApp == nil || !base.MCPApp.Enabled || base.MCPApp.Name != "Cloud E2E" || len(base.MCPApp.Models) != 1 {
		t.Fatalf("mcp_app did not reach the manifest: %+v", base.MCPApp)
	}

	// An entry that says the app MCP is off replaces a stale one, so turning it off takes effect.
	off := TenantConfig{}
	if err := json.Unmarshal([]byte(`{"mcp_app":{"enabled":false,"models":[]}}`), &off); err != nil {
		t.Fatal(err)
	}
	off.mergeRoutingInto(base)
	if base.MCPApp == nil || base.MCPApp.Enabled {
		t.Fatalf("an off entry did not replace the stale one: %+v", base.MCPApp)
	}

	// A tenant config with no entry leaves the base alone, as it does for the other maps.
	kept := &proxy.RouteManifest{MCPApp: &proxy.AppMCP{Enabled: true}}
	(&TenantConfig{}).mergeRoutingInto(kept)
	if kept.MCPApp == nil || !kept.MCPApp.Enabled {
		t.Fatalf("a tenant config with no mcp_app cleared the base entry: %+v", kept.MCPApp)
	}
}

// Cloud syncs effective app MCP settings into the tenant config's full mcp_app entry, so every
// setting arrives on the manifest, not only disabled operations.
func TestTenantConfigCarriesTheFullEffectiveAppMCPEntry(t *testing.T) {
	var tc TenantConfig
	raw := `{"mcp_app":{"enabled":true,"name":"Acme Tasks","instructions":"Manage tasks.","consent_url":"https://app.example/consent","dynamic_registration":false,"limits":{"per_user_in_flight":3,"per_user_per_minute":90,"per_project_in_flight":12},"disabled_operations":{"Task":["delete"]},"models":[{"model":"Task","table":"task","operations":["read"],"fields":[]}]}}`
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	base := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(base)
	app := base.MCPApp
	if app == nil || !app.Enabled || app.Name != "Acme Tasks" || app.Instructions != "Manage tasks." || app.ConsentURL != "https://app.example/consent" {
		t.Fatalf("settings did not reach the manifest: %+v", app)
	}
	if app.DynamicRegistrationEnabled() || app.Limits == nil || app.Limits.PerUserPerMinute != 90 || app.Limits.PerProjectInFlight != 12 {
		t.Fatalf("dynamic registration or limits did not reach the manifest: %+v", app)
	}
	if !app.Disabled("Task", "delete") || len(app.Models) != 1 {
		t.Fatalf("exposure did not reach the manifest: %+v", app)
	}
}
