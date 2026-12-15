package gateway

import (
	"context"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/site"
	"github.com/supatype/server/internal/siterebuild"
	"github.com/supatype/server/internal/studioauth"
)

// WithSiteRebuilds gives the gateway the content rebuild service the bootstrap built, so its routes are
// mounted at /admin/site-rebuilds.
func WithSiteRebuilds(s *siterebuild.Service) DepsOption {
	return func(d *Deps) { d.SiteRebuilds = s }
}

// siteRebuildsRoute is the content rebuild API. It lives beside the other Studio APIs and is judged
// by the Studio role, or the service role key the CLI and the control plane present.
func siteRebuildsRoute() Route {
	return Route{
		Pattern: siterebuild.Base,
		Verb:    MountAll,
		When:    func(d *Deps) bool { return d.SiteRebuilds != nil },
		Build: func(d *Deps) http.Handler {
			return d.SiteRebuilds.Handler(siterebuild.Access(studioauth.SiteRebuildAccess(d.Studio)))
		},
		Log: "mux: content rebuild API mounted at " + siterebuild.Base,
	}
}

// newSiteRebuildService builds the content rebuild service for this process. It always exists, so
// server.go has no branch to take: where it cannot run (one process answering for many projects, or
// no database) it says why, and its routes answer 503.
func newSiteRebuildService(cfg *config.Config, manifest func() *proxy.RouteManifest, perTenant bool) *siterebuild.Service {
	held := orEmptyManifest(manifest)
	return siterebuild.New(siterebuild.Deps{
		Manifest:  held,
		DSN:       cfg.SQLDSN(),
		PerTenant: perTenant,
		Sender:    siteRebuildSender(cfg, held),
		Project:   strings.TrimSpace(cfg.ManagedProjectRef),
	})
}

// siteRebuildSender is the control plane on Cloud, which keeps the target and its secrets and sends,
// and a direct sender everywhere else. A managed gateway with no address or key to reach the control
// plane fails closed: it has no egress and holds no target secret, and sending directly would skip
// the checks the control plane makes.
func siteRebuildSender(cfg *config.Config, manifest func() *proxy.RouteManifest) outbound.Sender {
	if cfg.IsManaged() {
		ref := strings.TrimSpace(cfg.ManagedProjectRef)
		source := strings.TrimRight(strings.TrimSpace(cfg.SiteSourceURL), "/")
		if ref == "" || source == "" || cfg.InternalHMACSecret == "" {
			return unconfiguredSender{}
		}
		return &outbound.ControlPlane{
			BaseURL: source, TenantID: ref, Secret: cfg.InternalHMACSecret,
			Target: func() *proxy.SiteRebuildTarget { return siteRebuildTargetOf(manifest) },
		}
	}
	return &outbound.Direct{
		Target:       func() *proxy.SiteRebuildTarget { return siteRebuildTargetOf(manifest) },
		AllowPrivate: cfg.SiteRebuildAllowPrivateAddresses,
	}
}

// siteRebuildTargetOf reads the target from the manifest being served now, or nil when none is.
func siteRebuildTargetOf(manifest func() *proxy.RouteManifest) *proxy.SiteRebuildTarget {
	if manifest == nil {
		return nil
	}
	if m := manifest(); m != nil {
		return m.SiteRebuildTarget
	}
	return nil
}

// withRebuildFold has the change-log listener count watched-table changes into the rebuild service.
func withRebuildFold(s *siterebuild.Service) func(*changelog.Config) {
	return func(c *changelog.Config) {
		c.Rebuild = s.Watching
		c.Fold = s.Fold
		c.RebuildReady = s.Ready
	}
}

// withRebuildDeployed has the site syncer mark a rebuild deployed once its version is the one served.
func withRebuildDeployed(s *siterebuild.Service) func(*site.Config) {
	return func(c *site.Config) {
		c.OnServed = func(ref *proxy.SiteRef) { s.MarkDeployed(context.Background(), ref.RebuildID, ref.Version) }
	}
}

// unconfiguredSender is what a managed gateway sends with when it cannot reach the control plane. Its
// answer is final, so the rebuild fails with a reason an operator can read instead of retrying.
type unconfiguredSender struct{}

func (unconfiguredSender) Send(context.Context, outbound.Delivery) outbound.Result {
	return outbound.Result{Outcome: outbound.Final, Reason: "control plane not configured"}
}
