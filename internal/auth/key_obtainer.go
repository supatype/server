package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/observability"
)

// KeyObtainer is what a token exchange sign-in needs from the integrations feature. It is declared
// here so this package never imports the integrations packages; the gateway wires the real one.
//
// Both methods answer nil, with no outside call, for an integration that has nothing to do: one
// whose connection does not obtain keys by token exchange, or whose tenant already holds a key.
type KeyObtainer interface {
	// ObtainOnSignIn fetches the tenant's key with the subject token and stores it sealed.
	ObtainOnSignIn(ctx context.Context, integration, tenant, subjectToken string) error
	// SessionValues returns the app_metadata values the integration's session lookup finds, for
	// the claims appMetadata does not hold yet. It makes no call when none is missing.
	SessionValues(ctx context.Context, integration, tenant string, appMetadata map[string]any) (map[string]any, error)
}

const (
	// keyObtainTimeout is the longest a sign-in waits for the outside service to hand over a key.
	keyObtainTimeout = 5 * time.Second
	// sessionLookupTimeout is the longest a sign-in waits for the session lookup.
	sessionLookupTimeout = 3 * time.Second
)

// TrustedSignIn is everything a token exchange sign-in takes from outside this package. It is one
// value so a caller that rebuilds the API on a configuration change carries all of it over, and
// cannot leave one part out.
type TrustedSignIn struct {
	// Keys is the cache of the trusted issuers' key sets. Passing the same cache each time keeps the
	// fetched keys across a rebuild. Nil means the API makes its own.
	Keys *trustedtoken.KeyCache
	// Obtainer is the integrations hook a sign-in calls. Nil means none.
	Obtainer KeyObtainer
	// Issuers supplies the trusted issuers integration definitions describe. Nil means none.
	Issuers IssuerSource
}

// WithTrustedSignIn sets what a token exchange sign-in takes from outside this package.
func WithTrustedSignIn(s TrustedSignIn) Option {
	return optionFunc(func(a *API) {
		a.trustedKeys, a.keyObtainer, a.issuerSource = s.Keys, s.Obtainer, s.Issuers
	})
}

// obtainKey asks for the tenant's key once the token is verified. A failure never fails the
// sign-in: the user signs in, the outcome is logged (integration, tenant, status; never the token
// or a key) and the next sign-in tries again. It reports whether the key step went through.
func (a *API) obtainKey(ctx context.Context, r *http.Request, res *trustedtoken.Result, subjectToken string) bool {
	if a.keyObtainer == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, keyObtainTimeout)
	defer cancel()
	if err := a.keyObtainer.ObtainOnSignIn(ctx, res.Integration, res.Tenant, subjectToken); err != nil {
		a.logKeyFailure(r, res, "key_unavailable")
		return false
	}
	return true
}

// sessionValues looks up the values the integration's session lookup names that the user lacks.
// Any failure leaves the user without them (so rules that need them match nothing) and the next
// sign-in tries again.
func (a *API) sessionValues(ctx context.Context, r *http.Request, res *trustedtoken.Result, appMetadata map[string]any) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, sessionLookupTimeout)
	defer cancel()
	values, err := a.keyObtainer.SessionValues(ctx, res.Integration, res.Tenant, appMetadata)
	if err != nil {
		a.logKeyFailure(r, res, "session_lookup_failed")
		return nil
	}
	return values
}

func (a *API) logKeyFailure(r *http.Request, res *trustedtoken.Result, status string) {
	observability.GetLogEntry(r).Entry.
		WithField("integration", res.Integration).
		WithField("tenant", res.Tenant).
		WithField("status", status).
		Warn("Token exchange sign-in carried on without integration data")
}
