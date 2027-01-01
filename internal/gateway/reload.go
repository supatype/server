package gateway

// What happens when the configuration on disk changes while the server is up.
//
// A platform drops updated files into the watch directory rather than
// restarting the pod, so the auth service is rebuilt in place: the background
// worker is told, a new API is built over the same database, and the handler
// every request goes through is swapped to it. The database connection, the
// template cache, the rate limiters and the trusted token key cache are
// deliberately carried over, because rebuilt ones would drop every open
// connection, re-read every template, reset every limiter's window and fetch
// every issuer's keys again on each edit.

import (
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/auth"
	"github.com/supatype/server/internal/auth/apiworker"
	"github.com/supatype/server/internal/auth/mailer/templatemailer"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/reloader"
	"github.com/supatype/server/internal/utilities"
)

type apiReloader struct {
	handler   *reloader.AtomicHandler
	worker    *apiworker.Worker
	db        *storage.Connection
	templates *templatemailer.Cache
	limiters  *auth.LimiterOptions
	// signIn is what a token exchange sign-in takes from outside the auth package, carried over to
	// every rebuilt API as one value so no part of it can be dropped.
	signIn auth.TrustedSignIn
	// encryption takes the database encryption settings of each new configuration to the parts of
	// the server outside the auth API that seal with them. Nil means none.
	encryption func(conf.DatabaseEncryptionConfiguration) error
	// mail takes each new configuration to what sends mail outside the auth API. Nil means none.
	mail func(*conf.GlobalConfiguration)
}

// Apply rebuilds the auth service over a new configuration and swaps it in.
func (r *apiReloader) Apply(latest *conf.GlobalConfiguration) {
	logrus.WithField("component", "reloader").Info("reloading api with new configuration")

	r.followEncryption(latest.Security.DBEncryption)
	if r.mail != nil {
		r.mail(latest)
	}
	r.worker.ReloadConfig(latest)
	r.handler.Store(auth.NewAPIWithVersion(
		latest, r.db, utilities.Version,
		auth.WithMailer(templatemailer.FromConfig(latest, r.templates)),
		r.limiters,
		auth.WithTrustedSignIn(r.signIn),
	))
}

// followEncryption hands the new database encryption settings to the parts outside the auth API. A
// set they refuse is logged, and they keep the one they had.
func (r *apiReloader) followEncryption(cfg conf.DatabaseEncryptionConfiguration) {
	if r.encryption == nil {
		return
	}
	if err := r.encryption(cfg); err != nil {
		logrus.WithField("component", "reloader").WithError(err).
			Error("the new database encryption settings cannot be used, so connection keys keep the previous ones")
	}
}
