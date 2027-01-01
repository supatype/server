package keyspace

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func TestTenantConfig_mergeRoutingInto(t *testing.T) {
	rt := true
	tc := &TenantConfig{
		PostgRESTURL:    "http://pg:3000",
		GraphQLURL:      "http://pg:3000",
		StorageURL:      "http://st:5000",
		Schema:          "tenant1",
		RealtimeEnabled: &rt,
	}
	m := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(m)
	if m.PostgRESTURL != "http://pg:3000" || m.GraphQLURL != "http://pg:3000" || m.StorageURL != "http://st:5000" || m.Schema != "tenant1" || !m.ServiceOn(proxy.ServiceRealtime, false) {
		t.Fatalf("mergeRoutingInto: %#v", m)
	}
}

func TestTenantConfig_mergeRoutingInto_nilPointersNoBoolChange(t *testing.T) {
	tc := &TenantConfig{PostgRESTURL: "http://x:3000"}
	m := &proxy.RouteManifest{Schema: "public", Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceRealtime: true})}
	tc.mergeRoutingInto(m)
	if !m.ServiceOn(proxy.ServiceRealtime, false) {
		t.Fatal("realtime should stay true when tenant omits pointer")
	}
}

func TestTenantConfig_mergeRoutingInto_corsOrigins(t *testing.T) {
	tc := &TenantConfig{CorsAllowedOrigins: []string{"https://a.example", "https://b.example"}}
	m := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(m)
	if len(m.CorsAllowedOrigins) != 2 || m.CorsAllowedOrigins[0] != "https://a.example" {
		t.Fatalf("CorsAllowedOrigins: %#v", m.CorsAllowedOrigins)
	}
}

// The list of sites that may frame the hosted one reaches the gateway only through tenant config, and
// a config that says nothing leaves what the manifest file said.
func TestTenantConfigCarriesFrameAncestors(t *testing.T) {
	m := &proxy.RouteManifest{FrameAncestors: []string{"https://file.example"}}
	(&TenantConfig{}).mergeRoutingInto(m)
	if !slices.Equal(m.FrameAncestors, []string{"https://file.example"}) {
		t.Fatalf("a config with no list changed it: %v", m.FrameAncestors)
	}
	tc := &TenantConfig{}
	if err := json.Unmarshal([]byte(`{"frame_ancestors":["https://partner.example"]}`), tc); err != nil {
		t.Fatal(err)
	}
	tc.mergeRoutingInto(m)
	if !slices.Equal(m.FrameAncestors, []string{"https://partner.example"}) {
		t.Fatalf("FrameAncestors = %v", m.FrameAncestors)
	}
	m.FrameAncestors[0] = "changed"
	if tc.FrameAncestors[0] != "https://partner.example" {
		t.Error("the manifest shares the config's list")
	}
}

// Cloud has no manifest file, so the hook map has to arrive through tenant config or a project's
// hooks are declared in its schema and never called: every hooked write proceeding unvalidated with
// nothing to show it.
func TestTenantConfigCarriesHooks(t *testing.T) {
	base := &proxy.RouteManifest{Schema: "public"}
	tc := &TenantConfig{
		Hooks: map[string]proxy.TableHooks{
			"posts": {"beforeChange": proxy.HookConfig{Function: "moderate", TimeoutMs: 2000}},
		},
	}

	tc.mergeRoutingInto(base)

	cfg, ok := base.Hooks["posts"]["beforeChange"]
	if !ok {
		t.Fatalf("hooks did not reach the manifest: %+v", base.Hooks)
	}
	if cfg.Function != "moderate" || cfg.TimeoutMs != 2000 {
		t.Fatalf("hook config = %+v, want moderate/2000", cfg)
	}
}

func TestTenantConfigWithoutHooksLeavesTheFileManifestAlone(t *testing.T) {
	// A tenant config that says nothing about hooks must not erase what the file said.
	base := &proxy.RouteManifest{
		Schema: "public",
		Hooks:  map[string]proxy.TableHooks{"posts": {"afterChange": proxy.HookConfig{Function: "index"}}},
	}
	(&TenantConfig{Schema: "public"}).mergeRoutingInto(base)

	if _, ok := base.Hooks["posts"]["afterChange"]; !ok {
		t.Fatalf("an unrelated tenant config dropped the hook map: %+v", base.Hooks)
	}
}

// The declaration has to arrive the same way, and an absent one is read as "nothing may be
// cached", so a control plane that carried hooks and not cache would switch every paid project's
// cache off and name the schema as the reason.
func TestTenantConfigCarriesTheCacheDeclaration(t *testing.T) {
	enabled := true
	base := &proxy.RouteManifest{Schema: "public"}
	tc := &TenantConfig{
		Cache: map[string]proxy.TableCache{"posts": {Enabled: &enabled}},
	}

	tc.mergeRoutingInto(base)

	got, ok := base.Cache["posts"]
	if !ok {
		t.Fatalf("the cache declaration did not reach the manifest: %+v", base.Cache)
	}
	if got.Enabled == nil || !*got.Enabled {
		t.Fatalf("declaration = %+v, want enabled", got)
	}
}

func TestTheCacheDeclarationIsReplacedWholesale(t *testing.T) {
	// A table dropped from the schema has to stop being cacheable. A per-table merge would keep
	// the old entry and go on permitting exactly the table the push removed.
	enabled := true
	base := &proxy.RouteManifest{
		Schema: "public",
		Cache:  map[string]proxy.TableCache{"drafts": {Enabled: &enabled}},
	}
	(&TenantConfig{Cache: map[string]proxy.TableCache{"posts": {Enabled: &enabled}}}).mergeRoutingInto(base)

	if _, stale := base.Cache["drafts"]; stale {
		t.Fatalf("a table the push removed is still declared: %+v", base.Cache)
	}
}

func TestTenantConfigWithoutACacheDeclarationLeavesTheFileManifestAlone(t *testing.T) {
	// Self-host reads its declaration from the manifest file. A tenant config that says nothing
	// about caching must not be the thing that turns it off.
	enabled := true
	base := &proxy.RouteManifest{
		Schema: "public",
		Cache:  map[string]proxy.TableCache{"posts": {Enabled: &enabled}},
	}
	(&TenantConfig{Schema: "public"}).mergeRoutingInto(base)

	if _, ok := base.Cache["posts"]; !ok {
		t.Fatalf("an unrelated tenant config dropped the declaration: %+v", base.Cache)
	}
}

func TestCloneDoesNotShareTheHookMap(t *testing.T) {
	// Per-tenant manifests are clones of the file manifest. A shared map would let one tenant's
	// reload mutate what another tenant's in-flight request is reading.
	original := &proxy.RouteManifest{
		Schema: "public",
		Hooks:  map[string]proxy.TableHooks{"posts": {"beforeChange": proxy.HookConfig{Function: "moderate"}}},
	}
	clone := proxy.CloneRouteManifest(original)
	clone.Hooks["posts"]["beforeChange"] = proxy.HookConfig{Function: "swapped"}

	if original.Hooks["posts"]["beforeChange"].Function != "moderate" {
		t.Fatal("the clone shared the original's hook map")
	}
}

// Every routing field the tenant config can carry has to reach the manifest, or
// a tenant sets something in the control plane and nothing happens.
func TestEveryRoutingFieldIsCarried(t *testing.T) {
	enabled := true
	tc := &TenantConfig{
		PostgRESTURL:            "http://rest",
		GraphQLURL:              "http://gql",
		StorageURL:              "http://store",
		AppMode:                 "proxy",
		AppUpstream:             "http://app",
		ViteDevURL:              "http://vite",
		AppStaticDir:            "/srv/app",
		Schema:                  "app",
		RealtimeEnabled:         &enabled,
		RealtimeURL:             "http://realtime",
		FunctionsEnabled:        &enabled,
		StorageEnabled:          &enabled,
		GraphQLEnabled:          &enabled,
		FunctionsWorkerURL:      "http://worker",
		FunctionWorkerURLs:      map[string]string{"fn": "http://fn", "blank": ""},
		StaticCacheHTML:         "no-store",
		StaticCacheHashedAssets: "max-age=60",
		StaticCachePrefixes:     map[string]string{"/docs": "max-age=300"},
	}

	m := &proxy.RouteManifest{}
	tc.mergeRoutingInto(m)

	for name, got := range map[string]string{
		"postgrest":     m.PostgRESTURL,
		"graphql":       m.GraphQLURL,
		"storage":       m.StorageURL,
		"app mode":      m.AppMode,
		"app upstream":  m.AppUpstream,
		"vite":          m.ViteDevURL,
		"static dir":    m.AppStaticDir,
		"schema":        m.Schema,
		"realtime url":  m.RealtimeURL,
		"functions url": m.FunctionsWorkerURL,
		"cache html":    m.StaticCacheHTML,
		"cache assets":  m.StaticCacheHashedAssets,
	} {
		if got == "" {
			t.Errorf("%s was dropped", name)
		}
	}
	if !m.ServiceOn(proxy.ServiceStorage, false) || !m.ServiceOn(proxy.ServiceGraphQL, false) {
		t.Errorf("a service switch was dropped: %+v", m)
	}
	if !m.ServiceOn(proxy.ServiceRealtime, false) || !m.ServiceOn(proxy.ServiceFunctions, false) {
		t.Errorf("a boolean was dropped: %+v", m)
	}
	if m.FunctionWorkerURLs["fn"] != "http://fn" {
		t.Errorf("worker URLs = %v", m.FunctionWorkerURLs)
	}
	// An empty value is not a URL, and writing it would route a function at
	// nothing.
	if _, present := m.FunctionWorkerURLs["blank"]; present {
		t.Error("an empty worker URL was written")
	}
	if m.StaticCachePrefixes["/docs"] != "max-age=300" {
		t.Errorf("cache prefixes = %v", m.StaticCachePrefixes)
	}
}

// Merging into a manifest that has the maps already adds to them rather than
// replacing them.
func TestMergingIntoExistingMaps(t *testing.T) {
	tc := &TenantConfig{
		FunctionWorkerURLs:  map[string]string{"b": "http://b"},
		StaticCachePrefixes: map[string]string{"/api": "max-age=1"},
	}
	m := &proxy.RouteManifest{
		FunctionWorkerURLs:  map[string]string{"a": "http://a"},
		StaticCachePrefixes: map[string]string{"/docs": "max-age=2"},
	}
	tc.mergeRoutingInto(m)

	if m.FunctionWorkerURLs["a"] != "http://a" || m.FunctionWorkerURLs["b"] != "http://b" {
		t.Errorf("worker URLs = %v", m.FunctionWorkerURLs)
	}
	if m.StaticCachePrefixes["/docs"] != "max-age=2" || m.StaticCachePrefixes["/api"] != "max-age=1" {
		t.Errorf("cache prefixes = %v", m.StaticCachePrefixes)
	}
}

// Nothing to merge, or nothing to merge into, is a no-op rather than a panic.
func TestMergingNothing(t *testing.T) {
	(*TenantConfig)(nil).mergeRoutingInto(&proxy.RouteManifest{})
	(&TenantConfig{Schema: "app"}).mergeRoutingInto(nil)
}

// The live site pointer rides the tenant config, so a keyspace rebuilt after a loss still serves the
// site, and a config that carries none leaves the manifest without one.
func TestTenantConfigCarriesTheSitePointer(t *testing.T) {
	site := &proxy.SiteRef{DeploymentID: "d1", Version: "v1", SPA: true, FilesSHA256: "abc", Token: "tok"}

	withSite := &proxy.RouteManifest{Schema: "public"}
	(&TenantConfig{Site: site}).mergeRoutingInto(withSite)
	if withSite.Site == nil || *withSite.Site != *site {
		t.Fatalf("site did not reach the manifest: %+v", withSite.Site)
	}

	without := &proxy.RouteManifest{Schema: "public"}
	(&TenantConfig{Schema: "app"}).mergeRoutingInto(without)
	if without.Site != nil {
		t.Fatalf("a config with no site produced one: %+v", without.Site)
	}
}

func TestTenantConfigSiteRoundTripsAsJSON(t *testing.T) {
	raw := `{"site":{"deployment_id":"d1","version":"v1","spa":true,"files_sha256":"abc","token":"tok"}}`
	var tc TenantConfig
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	if tc.Site == nil || tc.Site.DeploymentID != "d1" || !tc.Site.SPA || tc.Site.Token != "tok" || tc.Site.FilesSHA256 != "abc" {
		t.Fatalf("decoded %+v", tc.Site)
	}
}

// Cloud has no manifest file, so a project's public values arrive through tenant config or its
// deployed site reads none of them.
func TestTenantConfigCarriesPublicEnv(t *testing.T) {
	tc := &TenantConfig{PublicEnv: map[string]string{"STRIPE_PK": "pk_live_1"}}
	m := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(m)
	if m.PublicEnv["STRIPE_PK"] != "pk_live_1" {
		t.Fatalf("public env did not reach the manifest: %v", m.PublicEnv)
	}
	tc.PublicEnv["STRIPE_PK"] = "changed"
	if m.PublicEnv["STRIPE_PK"] != "pk_live_1" {
		t.Fatal("the manifest shares the tenant config's map")
	}
}

// The control plane writes the function deadlines as a `limits` object in the tenant config. They
// have to reach the manifest the functions proxy reads on every request.
func TestTenantConfigCarriesFunctionLimitsToTheManifest(t *testing.T) {
	var tc TenantConfig
	raw := `{"limits":{"functions_timeout_ms":400000,"functions_first_byte_ms":150000}}`
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	m := &proxy.RouteManifest{Schema: "public"}
	tc.mergeRoutingInto(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Limits map[string]int64 `json:"limits"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		t.Fatal(err)
	}
	generic := map[string]map[string]int64{"limits": envelope.Limits}
	if got := generic["limits"]; got["functions_timeout_ms"] != 400000 || got["functions_first_byte_ms"] != 150000 {
		t.Fatalf("limits did not reach the manifest: %s", out)
	}
}

// Cloud has no manifest file, so a project's schema-declared webhooks arrive through tenant config.
// They replace the manifest's map wholesale and are copied, so one reload cannot change another.
func TestTenantConfigCarriesWebhooks(t *testing.T) {
	base := &proxy.RouteManifest{
		Schema:   "public",
		Webhooks: proxy.Webhooks{"drafts": {"draftEvents": {Model: "Draft", Events: []string{"create"}}}},
	}
	tc := &TenantConfig{
		Webhooks: proxy.Webhooks{"posts": {"postEvents": {Model: "Post", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/hook"}}}},
	}
	tc.mergeRoutingInto(base)
	if _, stale := base.Webhooks["drafts"]; stale {
		t.Fatalf("a webhook the push removed is still declared: %+v", base.Webhooks)
	}
	got := base.Webhooks["posts"]["postEvents"]
	if got.Model != "Post" || len(got.Events) != 1 || got.URL.URL != "https://example.com/hook" {
		t.Fatalf("webhooks did not reach the manifest: %+v", base.Webhooks)
	}
	tc.Webhooks["posts"]["postEvents"].Events[0] = "delete"
	if base.Webhooks["posts"]["postEvents"].Events[0] != "create" {
		t.Fatal("the manifest shares the tenant config's webhook events")
	}
	(&TenantConfig{Schema: "public"}).mergeRoutingInto(base)
	if entry, ok := base.Webhooks["posts"]["postEvents"]; !ok || entry.Model != "Post" {
		t.Fatalf("an unrelated tenant config changed the webhooks: %+v", base.Webhooks)
	}
}

// A project's declared emails arrive the same way, replaced wholesale and copied.
func TestTenantConfigCarriesEmails(t *testing.T) {
	base := &proxy.RouteManifest{Emails: proxy.Emails{"drafts": {"old": {Model: "Draft"}}}}
	tc := &TenantConfig{Emails: proxy.Emails{"posts": {"published": {Model: "Post", Events: []string{"create"}}}}}
	tc.mergeRoutingInto(base)
	if _, stale := base.Emails["drafts"]; stale || base.Emails["posts"]["published"].Model != "Post" {
		t.Fatalf("emails were not replaced: %+v", base.Emails)
	}
	tc.Emails["posts"]["published"].Events[0] = "update"
	if base.Emails["posts"]["published"].Events[0] != "create" {
		t.Fatal("the manifest shares the tenant config's email events")
	}
	(&TenantConfig{Schema: "public"}).mergeRoutingInto(base)
	if len(base.Emails) != 1 {
		t.Fatalf("an unrelated tenant config changed the emails: %+v", base.Emails)
	}
}
