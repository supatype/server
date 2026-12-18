package gateway

import (
	"net/http"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/functions"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/webhooks"
)

// WithWebhooks gives the gateway the webhook service the bootstrap built, so its admin routes are
// mounted at /admin/v1/webhooks.
func WithWebhooks(s *webhooks.Service) DepsOption {
	return func(d *Deps) { d.Webhooks = s }
}

// webhooksAdminRoute is the schema-declared webhooks' admin API. It lives under /admin/v1 beside
// the functions and schedules admin APIs and is judged the same way: the service-role key, which
// Studio's proxy presents for an admin.
func webhooksAdminRoute() Route {
	return Route{
		Pattern: "/admin/v1/webhooks",
		Verb:    MountAll,
		When:    func(d *Deps) bool { return d.Webhooks != nil },
		Build: func(d *Deps) http.Handler {
			return functions.RequireServiceRoleMiddleware(d.Config)(d.Webhooks.Handler())
		},
		Log: "mux: webhooks admin API mounted at /admin/v1/webhooks",
	}
}

// newWebhooksService builds the webhook sender and history for this process.
func newWebhooksService(cfg *config.Config, manifest func() *proxy.RouteManifest, perTenant bool) *webhooks.Service {
	held := orEmptyManifest(manifest)
	dsn := cfg.SQLDSN()
	if perTenant {
		dsn = ""
	}
	return webhooks.New(webhooks.Deps{
		Manifest:             held,
		DSN:                  dsn,
		Sender:               webhooks.OutboundSender{Webhook: &outbound.SignedWebhook{AllowPrivate: cfg.WebhookAllowPrivateAddresses}},
		DefaultRetentionDays: cfg.WebhookDeliveryRetentionDays,
	})
}

// withWebhookFold has the change-log listener turn watched row changes into durable deliveries.
func withWebhookFold(s *webhooks.Service) func(*changelog.Config) {
	return func(c *changelog.Config) {
		c.Webhooks = s.Watching
		c.FoldWebhooks = s.Fold
		c.WebhooksReady = s.Ready
	}
}
