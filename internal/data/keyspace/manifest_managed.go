package keyspace

import (
	"context"
	"maps"
	"slices"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
	schedspec "github.com/supatype/server/internal/schedules/spec"
)

// LoadMergedManagedManifest builds the effective route manifest for a managed
// pod: start from fileManifest (typically SUPATYPE_MANIFEST_PATH), overlay
// routing fields from the tenant's KeyConfig, then overlay its KeyManifest
// when present, both named in the client's layout.
func LoadMergedManagedManifest(ctx context.Context, c Client, ref string, fileManifest *proxy.RouteManifest) (*proxy.RouteManifest, error) {
	out := proxy.CloneRouteManifest(fileManifest)

	tc, err := c.GetTenantConfig(ctx, ref)
	if err != nil {
		return nil, err
	}
	if tc != nil {
		tc.mergeRoutingInto(out)
	}

	raw, err := c.GetBytes(ctx, c.Layout().Tenant(ref, KeyManifest))
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 {
		overlay, err := proxy.ParseRouteManifestJSON(raw)
		if err != nil {
			return nil, err
		}
		proxy.MergeRouteManifest(out, overlay)
	}

	return out, nil
}

// mergeIntegrationsInto replaces the manifest's three integration maps wholesale, each on its own:
// an integration, a synced model or an erasure entry removed from the project has to stop at once,
// and a per-key merge would keep serving it.
func (tc *TenantConfig) mergeIntegrationsInto(m *proxy.RouteManifest) {
	if tc.Integrations != nil {
		m.Integrations = spec.CloneIntegrations(tc.Integrations)
	}
	if tc.Sources != nil {
		m.Sources = spec.CloneSources(tc.Sources)
	}
	if tc.Erasure != nil {
		m.Erasure = spec.CloneErasures(tc.Erasure)
	}
}

func (tc *TenantConfig) mergeRoutingInto(m *proxy.RouteManifest) {
	if tc == nil || m == nil {
		return
	}
	if tc.PostgRESTURL != "" {
		m.PostgRESTURL = tc.PostgRESTURL
	}
	if tc.GraphQLURL != "" {
		m.GraphQLURL = tc.GraphQLURL
	}
	if tc.StorageURL != "" {
		m.StorageURL = tc.StorageURL
	}
	if tc.AppMode != "" {
		m.AppMode = tc.AppMode
	}
	if tc.AppUpstream != "" {
		m.AppUpstream = tc.AppUpstream
	}
	if tc.ViteDevURL != "" {
		m.ViteDevURL = tc.ViteDevURL
	}
	if tc.AppStaticDir != "" {
		m.AppStaticDir = tc.AppStaticDir
	}
	if tc.Schema != "" {
		m.Schema = tc.Schema
	}
	if tc.RealtimeEnabled != nil {
		m.SetService(proxy.ServiceRealtime, *tc.RealtimeEnabled)
	}
	if tc.RealtimeURL != "" {
		m.RealtimeURL = tc.RealtimeURL
	}
	// Replaced wholesale, not merged per table: a hook removed from the schema has to stop firing, and
	// a per-key merge would keep calling it.
	if tc.Hooks != nil {
		m.Hooks = tc.Hooks
	}
	// Wholesale, like Hooks and for a sharper reason: the declaration is a ceiling, so a table
	// dropped from the schema has to stop being cacheable. A per-table merge would keep the old
	// entry and go on permitting exactly the table the push removed.
	if tc.Cache != nil {
		m.Cache = tc.Cache
	}
	// Wholesale too: restricted columns are only true as of the push that wrote them.
	if tc.Tables != nil {
		m.Tables = tc.Tables
	}
	// Wholesale too: a model dropped from the schema must stop being described.
	if tc.Models != nil {
		m.Models = tc.Models
	}
	// Wholesale, as the file manifest's overlay does: an exposure the schema dropped must stop being served.
	if tc.MCPApp != nil {
		m.MCPApp = tc.MCPApp
	}
	tc.mergeIntegrationsInto(m)
	// Wholesale, for the same reason: a CORS setting removed from the project has to stop.
	if tc.FunctionCORS != nil {
		m.FunctionCORS = maps.Clone(tc.FunctionCORS)
	}
	// Wholesale, for the same reason: a timed job removed from the project has to stop.
	if tc.Schedules != nil {
		m.Schedules = schedspec.CloneSchedules(tc.Schedules)
	}
	// Wholesale, for the same reason: a webhook removed from the schema has to stop firing.
	if tc.Webhooks != nil {
		m.Webhooks = proxy.CloneWebhooks(tc.Webhooks)
	}
	// Wholesale, for the same reason: an email removed from the project has to stop being sent.
	if tc.Emails != nil {
		m.Emails = proxy.CloneEmails(tc.Emails)
	}
	// Wholesale, each on its own: a model that no longer rebuilds the site has to stop at once.
	proxy.MergeRouteManifest(m, &proxy.RouteManifest{SiteRebuild: tc.SiteRebuild, SiteRebuildTarget: tc.SiteRebuildTarget})
	// Wholesale, as the file manifest's overlay does: a validator removed from the schema has to
	// stop running.
	if tc.Validators != nil {
		m.Validators = tc.Validators
	}
	// Wholesale, like the maps above: a limit the control plane dropped has to stop applying.
	if tc.Limits != nil {
		limits := *tc.Limits
		m.Limits = &limits
	}
	if tc.FunctionsEnabled != nil {
		m.SetService(proxy.ServiceFunctions, *tc.FunctionsEnabled)
	}
	if tc.StorageEnabled != nil {
		m.SetService(proxy.ServiceStorage, *tc.StorageEnabled)
	}
	if tc.GraphQLEnabled != nil {
		m.SetService(proxy.ServiceGraphQL, *tc.GraphQLEnabled)
	}
	if tc.FunctionsWorkerURL != "" {
		m.FunctionsWorkerURL = tc.FunctionsWorkerURL
	}
	if len(tc.FunctionWorkerURLs) > 0 {
		if m.FunctionWorkerURLs == nil {
			m.FunctionWorkerURLs = make(map[string]string)
		}
		for k, v := range tc.FunctionWorkerURLs {
			if v != "" {
				m.FunctionWorkerURLs[k] = v
			}
		}
	}
	if len(tc.CorsAllowedOrigins) > 0 {
		m.CorsAllowedOrigins = append([]string(nil), tc.CorsAllowedOrigins...)
	}
	if tc.FrameAncestors != nil {
		m.FrameAncestors = slices.Clone(tc.FrameAncestors)
	}
	// Through the manifest's own merge, so the flag is copied by one rule.
	proxy.MergeRouteManifest(m, &proxy.RouteManifest{SiteCredit: tc.SiteCredit})
	if tc.Site != nil {
		site := *tc.Site
		m.Site = &site
	}
	if len(tc.PublicEnv) > 0 {
		m.PublicEnv = maps.Clone(tc.PublicEnv)
	}
	if tc.StaticCacheHTML != "" {
		m.StaticCacheHTML = tc.StaticCacheHTML
	}
	if tc.StaticCacheHashedAssets != "" {
		m.StaticCacheHashedAssets = tc.StaticCacheHashedAssets
	}
	// Wholesale, including empty: a key removed from the revoked list must stop being refused.
	if tc.RevokedAPIKeyIDs != nil {
		m.RevokedAPIKeyIDs = slices.Clone(tc.RevokedAPIKeyIDs)
	}
	if len(tc.StaticCachePrefixes) > 0 {
		if m.StaticCachePrefixes == nil {
			m.StaticCachePrefixes = make(map[string]string)
		}
		for k, v := range tc.StaticCachePrefixes {
			m.StaticCachePrefixes[k] = v
		}
	}
}
