package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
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
