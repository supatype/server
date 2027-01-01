package gateway

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/emailoutbox"
	"github.com/supatype/server/internal/emailrender"
	"github.com/supatype/server/internal/functions"
	"github.com/supatype/server/internal/mailsend"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

// WithEmails gives the gateway the email designs and the send queue the bootstrap built, so their admin
// routes are mounted at /admin/v1/emails.
func WithEmails(s *emaildesigns.Service, sent *emailoutbox.Service) DepsOption {
	return func(d *Deps) { d.Emails, d.EmailOutbox = s, sent }
}

// emailsAdminRoute is the admin API of email designs and of sent emails, beside the webhooks one and judged the same way:
// the service-role key, which Studio's proxy presents for an admin.
func emailsAdminRoute() Route {
	return Route{
		Pattern: "/admin/v1/emails",
		Verb:    MountAll,
		When:    func(d *Deps) bool { return d.Emails != nil },
		Build: func(d *Deps) http.Handler {
			return functions.RequireServiceRoleMiddleware(d.Config)(emailsHandler(d))
		},
		Log: "mux: email designs admin API mounted at /admin/v1/emails",
	}
}

func emailsHandler(d *Deps) http.Handler {
	r := chi.NewRouter()
	if d.EmailOutbox != nil {
		r.Mount("/deliveries", d.EmailOutbox.Handler())
	}
	r.Mount("/", d.Emails.Handler())
	return r
}

// newEmailOutbox builds the send queue beside the designs. With no database it has no leader and
// sends nothing.
func newEmailOutbox(cfg *config.Config, manifest func() *proxy.RouteManifest, designs *emaildesigns.Service, perTenant bool, publicURL string) *emailoutbox.Service {
	deps := emailoutbox.Deps{
		Manifest: orEmptyManifest(manifest), Designs: designs, Secret: config.IntegrationSecret,
		PictureURL: pictureURL(publicURL), PerHour: cfg.EmailsPerHour, RetentionDays: cfg.EmailDeliveryRetentionDays,
	}
	if dsn := cfg.SQLDSN(); dsn != "" && !perTenant {
		leader, err := schedules.NewNamedLeader(dsn, emailoutbox.LeaderLock)
		if err != nil {
			logrus.WithError(err).Error("emails will not be sent: the database address cannot be read")
		} else {
			deps.Leader = leader
		}
	}
	return emailoutbox.New(deps)
}

// pictureURL gives the address a stored picture is public at. A picture in a private bucket does not
// show in an email.
func pictureURL(publicURL string) emailrender.PictureURL {
	return func(bucket, path string) (string, bool) {
		if publicURL == "" {
			return "", false
		}
		return strings.TrimRight(publicURL, "/") + "/storage/v1/object/public/" + url.PathEscape(bucket) + "/" +
			(&url.URL{Path: strings.TrimLeft(path, "/")}).EscapedPath(), true
	}
}

// emailAccount is how record emails are sent under cfg. They go out only where
// SUPATYPE_MAILER_RECORD_EMAILS says so, which a preview and local work do not: both can hold copies
// of real people's records.
func emailAccount(cfg *conf.GlobalConfiguration) emailoutbox.Account {
	switch {
	case cfg.IsDevMode():
		return emailoutbox.Account{Off: "local work does not send email"}
	case !cfg.Mailer.RecordEmails:
		return emailoutbox.Account{Off: "sending is off on this server. SUPATYPE_MAILER_RECORD_EMAILS turns it on"}
	}
	return emailoutbox.Account{Sender: mailsend.FromConfig(cfg, true)}
}

// withEmailFold has the change-log listener queue the emails of each committed change.
func withEmailFold(s *emailoutbox.Service) func(*changelog.Config) {
	return func(c *changelog.Config) { c.Emails, c.FoldEmails, c.EmailsReady = s.Watching, s.Fold, s.Ready }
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
