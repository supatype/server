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
}

// Apply rebuilds the auth service over a new configuration and swaps it in.
func (r *apiReloader) Apply(latest *conf.GlobalConfiguration) {
	log := logrus.WithField("component", "reloader")
	log.Info("reloading api with new configuration")

	if r.encryption != nil {
		if err := r.encryption(latest.Security.DBEncryption); err != nil {
			log.WithError(err).Error("the new database encryption settings cannot be used, so connection keys keep the previous ones")
		}
	}
	r.worker.ReloadConfig(latest)
	r.handler.Store(auth.NewAPIWithVersion(
		latest, r.db, utilities.Version,
		auth.WithMailer(templatemailer.FromConfig(latest, r.templates)),
		r.limiters,
		auth.WithTrustedSignIn(r.signIn),
	))
}
