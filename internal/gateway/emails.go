package gateway

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/emailrender"
	"github.com/supatype/server/internal/functions"
	"github.com/supatype/server/internal/proxy"
)

// WithEmails gives the gateway the email design service the bootstrap built, so its admin routes are
// mounted at /admin/v1/emails.
func WithEmails(s *emaildesigns.Service) DepsOption {
	return func(d *Deps) { d.Emails = s }
}

// emailsAdminRoute is the email designs' admin API, beside the webhooks one and judged the same way:
// the service-role key, which Studio's proxy presents for an admin.
func emailsAdminRoute() Route {
	return Route{
		Pattern: "/admin/v1/emails",
		Verb:    MountAll,
		When:    func(d *Deps) bool { return d.Emails != nil },
		Build: func(d *Deps) http.Handler {
			return functions.RequireServiceRoleMiddleware(d.Config)(d.Emails.Handler())
		},
		Log: "mux: email designs admin API mounted at /admin/v1/emails",
	}
}

// newEmailsService builds the email design service for this process. The shared multi-tenant gateway
// has no tenant database, so there it stays off.
func newEmailsService(cfg *config.Config, manifest func() *proxy.RouteManifest, perTenant bool) *emaildesigns.Service {
	dsn := cfg.SQLDSN()
	if perTenant {
		dsn = ""
	}
	held := orEmptyManifest(manifest)
	return emaildesigns.New(emaildesigns.Deps{Manifest: held, DSN: dsn, Check: emailCheck(held)})
}

// emailCheck refuses to publish a design that could not be drawn for its email: the merge tags it may
// use are the details the project declares.
func emailCheck(manifest func() *proxy.RouteManifest) func(string, json.RawMessage) error {
	return func(name string, design json.RawMessage) error {
		_, declared, _ := manifest().EmailNamed(name)
		return emailrender.Check(design, slices.Collect(maps.Keys(declared.Details)))
	}
}
