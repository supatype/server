package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/site"
	"github.com/supatype/server/internal/siterebuild"
)

func rebuildsRig(t *testing.T) *rig {
	t.Helper()
	svc := siterebuild.New(siterebuild.Deps{PerTenant: true})
	return newRigWith(t, "dev", nil, []DepsOption{WithSiteRebuilds(svc)})
}

// The content rebuild API is mounted where the contract puts it, judged before it answers, and says
// why when the tables are not open: the service role key gets the reason, nobody else gets in.
func TestTheContentRebuildAPIIsMountedAndJudged(t *testing.T) {
	r := rebuildsRig(t)
	for _, call := range []struct{ method, target string }{
		{http.MethodGet, "/admin/site-rebuilds"},
		{http.MethodPost, "/admin/site-rebuilds"},
		{http.MethodPost, "/admin/site-rebuilds/test"},
		{http.MethodGet, "/admin/site-rebuilds/0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"},
		{http.MethodPost, "/admin/site-rebuilds/0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77/deployed"},
	} {
		if rec := r.do(call.method, call.target, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without credentials: status = %d, want 401", call.method, call.target, rec.Code)
		}
	}
	rec := r.do(http.MethodGet, "/admin/site-rebuilds", asServiceRole)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "rebuilds_unavailable") {
		t.Errorf("GET with the service role key: status = %d, body %s, want 503 rebuilds_unavailable", rec.Code, rec.Body.String())
	}
	if _, reached := r.lastHit(); reached {
		t.Error("a rebuild request reached an upstream; the service answers it itself")
	}
}

func TestWithoutTheServiceTheRebuildRoutesAreNotMounted(t *testing.T) {
	r := newRigWith(t, "dev", nil, nil)
	if rec := r.do(http.MethodGet, "/admin/site-rebuilds", asServiceRole); rec.Code == http.StatusServiceUnavailable && strings.Contains(rec.Body.String(), "rebuilds_unavailable") {
		t.Error("the route exists with no service behind it")
	}
}

// A managed gateway that cannot reach the control plane must not send on its own: it has no egress
// and holds no target secret, and a direct send would skip the control plane's checks.
func TestAManagedGatewayWithoutAControlPlaneFailsClosed(t *testing.T) {
	manifest := func() *proxy.RouteManifest {
		return &proxy.RouteManifest{SiteRebuildTarget: &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "https://hooks.example.com/x"}}
	}
	for name, cfg := range map[string]*config.Config{
		"no key":  {Mode: "managed", ManagedProjectRef: "abcd1234", SiteSourceURL: "http://cp:4001"},
		"no addr": {Mode: "managed", ManagedProjectRef: "abcd1234", InternalHMACSecret: "s"},
		"no ref":  {Mode: "managed", SiteSourceURL: "http://cp:4001", InternalHMACSecret: "s"},
	} {
		sender := siteRebuildSender(cfg, manifest)
		if _, direct := sender.(*outbound.Direct); direct {
			t.Errorf("%s: a managed gateway fell back to sending directly", name)
		}
		res := sender.Send(context.Background(), outbound.Delivery{ID: "i", Body: []byte(`{}`)})
		if res.Outcome != outbound.Final || !strings.Contains(res.Reason, "control plane not configured") {
			t.Errorf("%s: result = %+v, want Final, control plane not configured", name, res)
		}
	}
}

// Cloud sends through the control plane, which holds the target and its secrets. Everywhere else the
// server sends itself.
func TestTheSenderIsTheControlPlaneOnCloudAndDirectElsewhere(t *testing.T) {
	manifest := func() *proxy.RouteManifest { return &proxy.RouteManifest{} }
	managed := &config.Config{Mode: "managed", ManagedProjectRef: "abcd1234", SiteSourceURL: "http://cp:4001/", InternalHMACSecret: "s"}
	cp, ok := siteRebuildSender(managed, manifest).(*outbound.ControlPlane)
	if !ok || cp.BaseURL != "http://cp:4001" || cp.TenantID != "abcd1234" || cp.Secret != "s" {
		t.Errorf("managed sender = %#v", siteRebuildSender(managed, manifest))
	}
	for name, cfg := range map[string]*config.Config{
		"self-host": {Mode: "standalone"},
	} {
		if _, ok := siteRebuildSender(cfg, manifest).(*outbound.Direct); !ok {
			t.Errorf("%s: sender = %T, want Direct", name, siteRebuildSender(cfg, manifest))
		}
	}
	allow := siteRebuildSender(&config.Config{SiteRebuildAllowPrivateAddresses: true}, manifest).(*outbound.Direct)
	if !allow.AllowPrivate {
		t.Error("SUPATYPE_SITE_REBUILD_ALLOW_PRIVATE_ADDRESSES was not carried to the sender")
	}
}

func watchedPosts() func() *proxy.RouteManifest {
	return func() *proxy.RouteManifest {
		return &proxy.RouteManifest{SiteRebuild: map[string]proxy.TableSiteRebuild{"posts": {Model: "Post", Sites: proxy.AllSites()}}}
	}
}

// The direct sender reads the target from the manifest being served at the moment of each attempt,
// so a push is followed without a restart.
func TestTheDirectSenderReadsTheTargetOfTheManifestServedNow(t *testing.T) {
	target := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildGitHub, Repo: "acme/site"}
	served := &proxy.RouteManifest{}
	sender := siteRebuildSender(&config.Config{Mode: "standalone"}, func() *proxy.RouteManifest { return served }).(*outbound.Direct)
	if sender.Target() != nil {
		t.Fatal("a manifest with no target has none")
	}
	served = &proxy.RouteManifest{SiteRebuildTarget: target}
	if sender.Target() != target {
		t.Error("a pushed target must be the one the next attempt uses")
	}
}

func TestTheTargetReaderHandlesAMissingOrNilManifest(t *testing.T) {
	if got := siteRebuildTargetOf(nil); got != nil {
		t.Errorf("nil reader returned %+v, want nil", got)
	}
	if got := siteRebuildTargetOf(func() *proxy.RouteManifest { return nil }); got != nil {
		t.Errorf("nil manifest returned %+v, want nil", got)
	}
}

// On Cloud, a gateway with a supatype target asks the control plane to enqueue a build through its
// internal builds route instead of making an outbound request; github and webhook stay on /send.
func TestTheControlPlaneSenderEnqueuesABuildForASupatypeTarget(t *testing.T) {
	served := &proxy.RouteManifest{SiteRebuildTarget: &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildSupatype}}
	managed := &config.Config{Mode: "managed", ManagedProjectRef: "abcd1234", SiteSourceURL: "http://cp:4001", InternalHMACSecret: "s"}
	sender := siteRebuildSender(managed, func() *proxy.RouteManifest { return served })
	cp, ok := sender.(*outbound.ControlPlane)
	if !ok || cp.Target == nil {
		t.Fatalf("managed sender = %#v, want ControlPlane with a target reader", sender)
	}
	if got := cp.Target(); got == nil || got.Kind != proxy.SiteRebuildSupatype {
		t.Errorf("target = %+v, want the supatype target", got)
	}
	served.SiteRebuildTarget = &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "https://hooks.example.com/x"}
	if got := cp.Target(); got == nil || got.Kind != proxy.SiteRebuildWebhook {
		t.Errorf("a pushed webhook target must be followed: %+v", got)
	}
}

// A service that is still starting holds the change-log slot: the listener counts changes into it
// only when it can, and a batch it gets before then is held with ErrNotReady, not dropped.
func TestTheChangeLogListenerCountsIntoTheRebuildServiceOnlyWhenItIsReady(t *testing.T) {
	svc := newSiteRebuildService(&config.Config{}, watchedPosts(), false)
	var cfg changelog.Config
	withRebuildFold(svc)(&cfg)
	if _, watching := cfg.Rebuild()["posts"]; !watching {
		t.Errorf("the listener must be told which tables feed a rebuild, got %v", cfg.Rebuild())
	}
	if cfg.RebuildReady() {
		t.Error("a service whose tables are not open is not ready")
	}
	err := cfg.Fold(context.Background(), []changelog.FoldTxn{{CommitLSN: "0/10", Tables: map[string]changelog.OpCounts{"posts": {Insert: 1}}}})
	if !errors.Is(err, siterebuild.ErrNotReady) {
		t.Errorf("a batch that arrives before the tables open is held, got %v", err)
	}
}

// Where the service cannot run it names no tables, so the listener neither reads nor folds for it.
func TestAServiceForManyProjectsWatchesNothing(t *testing.T) {
	svc := newSiteRebuildService(&config.Config{}, nil, true)
	svc.Run(canceled())
	if len(svc.Watching()) != 0 || svc.Ready() {
		t.Errorf("watching %v, ready %v", svc.Watching(), svc.Ready())
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// The site syncer tells the service which rebuild a served version answered. A pointer from before
// rebuilds carried none, and a service with no tables open leaves an id alone.
func TestTheSyncerTellsTheRebuildServiceWhatItServed(t *testing.T) {
	svc := newSiteRebuildService(&config.Config{}, watchedPosts(), false)
	var cfg site.Config
	withRebuildDeployed(svc)(&cfg)
	if cfg.OnServed == nil {
		t.Fatal("the syncer has no one to tell")
	}
	cfg.OnServed(&proxy.SiteRef{Version: "v1", RebuildID: "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"})
	cfg.OnServed(&proxy.SiteRef{Version: "v1"})
}
