package proxy

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The JSON `supatype push` writes, as the build contract gives it.
const siteRebuildManifest = `{
  "schema": "public",
  "site_rebuild": {
    "posts":   { "model": "Post", "sites": "all", "visibleAt": "published_at" },
    "authors": { "model": "Author", "sites": "all" },
    "notes":   { "model": "Note", "sites": ["blog", "docs"] }
  },
  "site_rebuild_target": { "kind": "github", "repo": "acme/site", "event": "supatype-content", "token": { "env": "SITE_GITHUB_TOKEN" } },
  "limits": { "site_rebuilds_per_hour": 60 },
  "site": { "deployment_id": "d1", "version": "v1", "files_sha256": "x", "token": "t", "rebuild_id": "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77" }
}`

func loadSiteRebuildManifest(t *testing.T) *RouteManifest {
	t.Helper()
	m, err := ParseRouteManifestJSON([]byte(siteRebuildManifest))
	if err != nil {
		t.Fatalf("a manifest with site_rebuild failed to load: %v", err)
	}
	return m
}

func TestSiteRebuildLoadsFromTheManifest(t *testing.T) {
	m := loadSiteRebuildManifest(t)
	posts := m.SiteRebuild["posts"]
	if posts.Model != "Post" || !posts.Sites.All || posts.VisibleAt != "published_at" {
		t.Errorf("posts = %+v", posts)
	}
	if got := m.SiteRebuild["notes"].Sites; got.All || !reflect.DeepEqual(got.Names, []string{"blog", "docs"}) {
		t.Errorf("notes sites = %+v", got)
	}
	target := m.SiteRebuildTarget
	if target == nil || target.Kind != SiteRebuildGitHub || target.Repo != "acme/site" || target.Token == nil || target.Token.Env != "SITE_GITHUB_TOKEN" {
		t.Errorf("target = %+v", target)
	}
	if got := m.Limits.SiteRebuildLimit(); got != 60 {
		t.Errorf("limit = %d, want 60", got)
	}
	if m.Site == nil || m.Site.RebuildID != "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77" {
		t.Errorf("site pointer = %+v", m.Site)
	}
}

func TestSiteRebuildRoundTripsAndAnOldManifestWritesNoKey(t *testing.T) {
	out, err := json.Marshal(loadSiteRebuildManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseRouteManifestJSON(out)
	if err != nil {
		t.Fatalf("the written manifest does not load: %v", err)
	}
	if !reflect.DeepEqual(back.SiteRebuild, loadSiteRebuildManifest(t).SiteRebuild) {
		t.Errorf("site_rebuild changed on a round trip: %+v", back.SiteRebuild)
	}
	old, err := json.Marshal(&RouteManifest{Schema: "public"})
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(old, &generic); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"site_rebuild", "site_rebuild_target"} {
		if _, ok := generic[key]; ok {
			t.Errorf("a manifest with none wrote %q: %s", key, old)
		}
	}
}

func TestSiteSelectorRefusesAnythingButAllOrANamedList(t *testing.T) {
	for _, bad := range []string{`"blog"`, `[]`, `3`, `{}`} {
		var s SiteSelector
		if err := json.Unmarshal([]byte(bad), &s); err == nil {
			t.Errorf("%s was accepted as %+v", bad, s)
		}
	}
}

func TestSiteSelectorUnionKeepsAllAndMergesNames(t *testing.T) {
	a := SiteSelector{Names: []string{"docs", "blog"}}
	b := SiteSelector{Names: []string{"blog", "shop"}}
	if got := a.Union(b); got.All || !reflect.DeepEqual(got.Names, []string{"blog", "docs", "shop"}) {
		t.Errorf("union of lists = %+v", got)
	}
	if got := a.Union(AllSites()); !got.All {
		t.Errorf("union with all = %+v", got)
	}
}

func TestCloneSiteRebuildIsDeep(t *testing.T) {
	m := loadSiteRebuildManifest(t)
	c := CloneRouteManifest(m)
	c.SiteRebuild["notes"].Sites.Names[0] = "changed"
	delete(c.SiteRebuild, "posts")
	c.SiteRebuildTarget.Token.Env = "OTHER"
	if m.SiteRebuild["notes"].Sites.Names[0] != "blog" || len(m.SiteRebuild) != 3 || m.SiteRebuildTarget.Token.Env != "SITE_GITHUB_TOKEN" {
		t.Errorf("writing the clone reached the original: %+v", m.SiteRebuild)
	}
}

// A model that stops rebuilding has to stop at once, so the overlay replaces the map and does not
// merge into it. An overlay that says nothing leaves it alone.
func TestSiteRebuildOverlayReplacesWholesale(t *testing.T) {
	base := loadSiteRebuildManifest(t)
	MergeRouteManifest(base, &RouteManifest{})
	if len(base.SiteRebuild) != 3 || base.SiteRebuildTarget == nil {
		t.Fatalf("an overlay with no key changed the base: %+v", base.SiteRebuild)
	}
	overlay := &RouteManifest{SiteRebuild: map[string]TableSiteRebuild{"pages": {Model: "Page", Sites: AllSites()}}}
	MergeRouteManifest(base, overlay)
	if len(base.SiteRebuild) != 1 || base.SiteRebuild["pages"].Model != "Page" {
		t.Errorf("after the overlay = %+v", base.SiteRebuild)
	}
	MergeRouteManifest(base, &RouteManifest{SiteRebuild: map[string]TableSiteRebuild{}})
	if len(base.SiteRebuild) != 0 {
		t.Errorf("an empty overlay did not clear the map: %+v", base.SiteRebuild)
	}
}

func TestSiteRebuildLimitOfANilOrNegativeLimitsIsNone(t *testing.T) {
	var none *RouteLimits
	if none.SiteRebuildLimit() != 0 || (&RouteLimits{SiteRebuildsPerHour: -3}).SiteRebuildLimit() != 0 {
		t.Error("no limit must read as zero")
	}
}

func TestAWebhookURLIsALiteralOrAnEnvReferenceAndRoundTripsAsEither(t *testing.T) {
	cases := map[string]SiteRebuildTarget{
		`{"kind":"webhook","url":"https://hooks.example.com/x","secret":{"env":"HOOK"}}`: {Kind: SiteRebuildWebhook, URL: "https://hooks.example.com/x", Secret: &EnvRef{Env: "HOOK"}},
		`{"kind":"webhook","url":{"env":"BUILD_HOOK"},"secret":{"env":"HOOK"}}`:          {Kind: SiteRebuildWebhook, URLEnv: &EnvRef{Env: "BUILD_HOOK"}, Secret: &EnvRef{Env: "HOOK"}},
	}
	for raw, want := range cases {
		m, err := ParseRouteManifestJSON([]byte(`{"schema":"public","site_rebuild_target":` + raw + `}`))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if !reflect.DeepEqual(*m.SiteRebuildTarget, want) {
			t.Errorf("%s: target = %+v, want %+v", raw, *m.SiteRebuildTarget, want)
		}
		out, err := json.Marshal(m.SiteRebuildTarget)
		if err != nil {
			t.Fatal(err)
		}
		if !jsonEqual(t, out, []byte(raw)) {
			t.Errorf("round trip = %s, want %s", out, raw)
		}
	}
}

func TestAWebhookURLThatIsNeitherAStringNorAnEnvReferenceIsRefused(t *testing.T) {
	for _, url := range []string{`5`, `{"env":""}`, `{"name":"X"}`, `["https://x"]`} {
		raw := `{"schema":"public","site_rebuild_target":{"kind":"webhook","url":` + url + `}}`
		if _, err := ParseRouteManifestJSON([]byte(raw)); err == nil {
			t.Errorf("url %s was accepted", url)
		}
	}
}

func TestCloningATargetKeepsTheURLEnvReferenceDeep(t *testing.T) {
	in := &SiteRebuildTarget{Kind: SiteRebuildWebhook, URLEnv: &EnvRef{Env: "A"}}
	c := cloneSiteRebuildTarget(in)
	c.URLEnv.Env = "B"
	if in.URLEnv.Env != "A" {
		t.Error("the clone shares the URL reference with the original")
	}
}

func TestASupatypeTargetLoadsRoundTripsAndTakesNoRepoURLOrSecret(t *testing.T) {
	m, err := ParseRouteManifestJSON([]byte(`{"schema":"public","site_rebuild_target":{"kind":"supatype"}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := SiteRebuildTarget{Kind: SiteRebuildSupatype}
	if m.SiteRebuildTarget == nil || *m.SiteRebuildTarget != want {
		t.Fatalf("target = %+v, want %+v", m.SiteRebuildTarget, want)
	}
	out, err := json.Marshal(m.SiteRebuildTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(t, out, []byte(`{"kind":"supatype"}`)) {
		t.Errorf("round trip = %s", out)
	}
	for _, extra := range []string{
		`"repo":"acme/site"`, `"event":"x"`, `"token":{"env":"T"}`, `"url":"https://example.com/hook"`,
		`"url":{"env":"BUILD_HOOK"}`, `"secret":{"env":"HOOK"}`,
	} {
		raw := `{"schema":"public","site_rebuild_target":{"kind":"supatype",` + extra + `}}`
		if _, err := ParseRouteManifestJSON([]byte(raw)); err == nil {
			t.Errorf("a supatype target with %s was accepted", extra)
		}
	}
	bad := []SiteRebuildTarget{
		{Kind: SiteRebuildSupatype, Repo: "acme/site"},
		{Kind: SiteRebuildSupatype, URL: "https://example.com/hook"},
		{Kind: SiteRebuildSupatype, Secret: &EnvRef{Env: "HOOK"}},
	}
	for _, target := range bad {
		if _, err := json.Marshal(target); err == nil {
			t.Errorf("%+v was marshaled as a supatype target", target)
		}
	}
}

func TestTheSiteRebuildTargetUnmarshalRefusesBadShapesAndAllowsNoKind(t *testing.T) {
	var target SiteRebuildTarget
	if err := json.Unmarshal([]byte(`{}`), &target); err != nil {
		t.Fatalf("target with no kind: %v", err)
	}
	if target.Kind != "" {
		t.Errorf("kind = %q, want empty", target.Kind)
	}
	if err := json.Unmarshal([]byte(`{"kind":"github","repo":123}`), &target); err == nil {
		t.Error("a non-string repo field was accepted")
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
