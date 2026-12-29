package keyspace

import (
	"encoding/json"
	"reflect"
	"strings"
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

// tenantConfigOf reads a tenant config as the control plane writes it.
func tenantConfigOf(t *testing.T, raw string) *TenantConfig {
	t.Helper()
	var tc TenantConfig
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	return &tc
}

// Cloud has no manifest file, so what rebuilds a project's static site arrives through the tenant
// config. Without it a managed gateway watched no model and had no target, so publishing rebuilt nothing.
func TestTenantConfigCarriesTheSiteRebuildMapAndTarget(t *testing.T) {
	tc := tenantConfigOf(t, `{
		"site_rebuild":{
			"page":{"model":"Page","sites":"all","visibleAt":"published_at"},
			"_global_cv":{"model":"Cv","sites":"all"},
			"docs":{"model":"Doc","sites":["docs"]}},
		"site_rebuild_target":{"kind":"supatype"}}`)
	base := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(base)

	want := map[string]proxy.TableSiteRebuild{
		"page":       {Model: "Page", Sites: proxy.AllSites(), VisibleAt: "published_at"},
		"_global_cv": {Model: "Cv", Sites: proxy.AllSites()},
		"docs":       {Model: "Doc", Sites: proxy.SiteSelector{Names: []string{"docs"}}},
	}
	if !reflect.DeepEqual(base.SiteRebuild, want) {
		t.Errorf("site_rebuild = %+v, want %+v", base.SiteRebuild, want)
	}
	if base.SiteRebuildTarget == nil || base.SiteRebuildTarget.Kind != proxy.SiteRebuildSupatype {
		t.Errorf("site_rebuild_target = %+v, want the supatype target", base.SiteRebuildTarget)
	}
}

// Every kind of target reads through the tenant config, a webhook address held in a secret included.
func TestTenantConfigCarriesEveryKindOfRebuildTarget(t *testing.T) {
	for raw, want := range map[string]proxy.SiteRebuildTarget{
		`{"kind":"github","repo":"acme/site","event":"content","token":{"env":"GH_TOKEN"}}`: {
			Kind: proxy.SiteRebuildGitHub, Repo: "acme/site", Event: "content", Token: &proxy.EnvRef{Env: "GH_TOKEN"}},
		`{"kind":"webhook","url":"https://ci.example.com/hook","secret":{"env":"HOOK_SECRET"}}`: {
			Kind: proxy.SiteRebuildWebhook, URL: "https://ci.example.com/hook", Secret: &proxy.EnvRef{Env: "HOOK_SECRET"}},
		`{"kind":"webhook","url":{"env":"HOOK_URL"},"secret":{"env":"HOOK_SECRET"}}`: {
			Kind: proxy.SiteRebuildWebhook, URLEnv: &proxy.EnvRef{Env: "HOOK_URL"}, Secret: &proxy.EnvRef{Env: "HOOK_SECRET"}},
	} {
		base := &proxy.RouteManifest{}
		tenantConfigOf(t, `{"site_rebuild_target":`+raw+`}`).mergeRoutingInto(base)
		if base.SiteRebuildTarget == nil || !reflect.DeepEqual(*base.SiteRebuildTarget, want) {
			t.Errorf("%s: target = %+v, want %+v", raw, base.SiteRebuildTarget, want)
		}
	}
}

func TestTheSiteRebuildMapIsReplacedWholesale(t *testing.T) {
	base := &proxy.RouteManifest{}
	tenantConfigOf(t, `{"site_rebuild":{"page":{"model":"Page","sites":"all"},"drafts":{"model":"Draft","sites":"all"}}}`).mergeRoutingInto(base)
	if len(base.SiteRebuild) != 2 {
		t.Fatalf("the first config did not reach the manifest: %+v", base.SiteRebuild)
	}
	tenantConfigOf(t, `{"site_rebuild":{"page":{"model":"Page","sites":"all"}}}`).mergeRoutingInto(base)
	if _, stale := base.SiteRebuild["drafts"]; stale || len(base.SiteRebuild) != 1 {
		t.Fatalf("a model the push removed still rebuilds the site: %+v", base.SiteRebuild)
	}
}

// The two keys stand alone: a config with neither changes nothing, and one with a map keeps the target.
func TestTenantConfigWithoutSiteRebuildLeavesTheBaseAlone(t *testing.T) {
	base := &proxy.RouteManifest{
		SiteRebuild:       map[string]proxy.TableSiteRebuild{"posts": {Model: "Post", Sites: proxy.AllSites()}},
		SiteRebuildTarget: &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildSupatype},
	}
	tenantConfigOf(t, `{"schema":"public"}`).mergeRoutingInto(base)
	if _, ok := base.SiteRebuild["posts"]; !ok || base.SiteRebuildTarget == nil {
		t.Fatalf("an unrelated tenant config cleared the rebuild settings: %+v, %+v", base.SiteRebuild, base.SiteRebuildTarget)
	}
	tenantConfigOf(t, `{"site_rebuild":{"page":{"model":"Page","sites":"all"}}}`).mergeRoutingInto(base)
	if _, ok := base.SiteRebuild["page"]; !ok || base.SiteRebuildTarget == nil {
		t.Fatalf("a config with only a map lost it or the target: %+v, %+v", base.SiteRebuild, base.SiteRebuildTarget)
	}
}

// Everything a push can put in the manifest has to have a tenant config field and be merged from it,
// or the feature is off on Cloud only, in silence. `services` is the one key told another way: the
// control plane writes a switch for each service (storage_enabled and so on).
func TestTenantConfigCarriesEveryManifestKey(t *testing.T) {
	tenantFields := fieldsByKey(reflect.TypeFor[TenantConfig]())
	for key, manifestField := range fieldsByKey(reflect.TypeFor[proxy.RouteManifest]()) {
		if key == "services" {
			continue
		}
		tenantField, ok := tenantFields[key]
		if !ok {
			t.Errorf("the manifest key %q has no TenantConfig field, so a managed gateway never sees it", key)
			continue
		}
		var tc TenantConfig
		var m proxy.RouteManifest
		field := reflect.ValueOf(&tc).Elem().FieldByIndex(tenantField.Index)
		field.Set(nonEmpty(field.Type()))
		tc.mergeRoutingInto(&m)
		if reflect.ValueOf(m).FieldByIndex(manifestField.Index).IsZero() {
			t.Errorf("mergeRoutingInto does not copy %q, so a managed gateway never sees it", key)
		}
	}
}

// fieldsByKey is a struct's fields by the JSON key each is read from.
func fieldsByKey(typ reflect.Type) map[string]reflect.StructField {
	fields := map[string]reflect.StructField{}
	for f := range typ.Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); f.IsExported() && name != "" && name != "-" {
			fields[name] = f
		}
	}
	return fields
}

// nonEmpty is a value of typ that a merge counts as set: a map or list of one, or a non-empty string.
func nonEmpty(typ reflect.Type) reflect.Value {
	v := reflect.New(typ).Elem()
	switch typ.Kind() {
	case reflect.Map:
		v.Set(reflect.MakeMap(typ))
		v.SetMapIndex(nonEmpty(typ.Key()), nonEmpty(typ.Elem()))
	case reflect.Slice:
		v.Set(reflect.Append(v, nonEmpty(typ.Elem())))
	case reflect.Pointer:
		v.Set(reflect.New(typ.Elem()))
	case reflect.String:
		v.SetString("x")
	}
	return v
}
