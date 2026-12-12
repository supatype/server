package auth

import (
	"errors"
	"net/http"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/observability"
)

// IssuerSource supplies trusted issuers that come from integration definitions. It is declared here
// so this package never imports the integrations packages. It is read on every token exchange and
// nothing it returns is kept past that request, so a changed definition or secret is seen at once.
type IssuerSource interface {
	// TrustedIssuers returns one entry per usable definition (more than one when a secret is being
	// rotated) and the names of definitions that could not be turned into an entry, for example
	// because a secret is not set. It never returns a secret in the names.
	TrustedIssuers() (entries conf.TrustedTokenIssuers, unusable []conf.UnusableIssuer)
}

// WithIssuerSource sets where definition issuers come from. A nil value is ignored.
func WithIssuerSource(s IssuerSource) Option {
	return optionFunc(func(a *API) {
		a.issuerSource = s
	})
}

// exchangeVerifier returns the verifier for this request and the names of definitions that could
// not be used. The SUPATYPE_TRUSTED_TOKEN_ISSUERS setting stays in force; a definition with the same
// name replaces its entry. A nil verifier means token exchange is off: nothing is trusted anywhere.
func (a *API) exchangeVerifier(r *http.Request) (*trustedtoken.Verifier, []conf.UnusableIssuer) {
	configured := a.config.TrustedTokenIssuers
	if a.issuerSource == nil {
		if len(configured) == 0 {
			return nil, nil
		}
		return a.trustedTokens, nil
	}
	defined, unusable := a.issuerSource.TrustedIssuers()
	if len(defined) == 0 && len(unusable) == 0 && len(configured) == 0 {
		return nil, nil
	}
	if len(defined) == 0 {
		return a.trustedTokens, unusable
	}
	merged := a.mergeIssuers(r, configured, defined)
	return trustedtoken.NewVerifier(merged, a.trustedKeys, a.Now), unusable
}

// mergeIssuers puts the definitions' entries first and keeps a configured entry only when no
// definition has its name. A name in both is warned about, once for the life of this API.
func (a *API) mergeIssuers(r *http.Request, configured, defined conf.TrustedTokenIssuers) conf.TrustedTokenIssuers {
	byDefinition := make(map[string]bool, len(defined))
	for _, e := range defined {
		byDefinition[e.Name] = true
	}
	merged := append(conf.TrustedTokenIssuers{}, defined...)
	for _, e := range configured {
		if !byDefinition[e.Name] {
			merged = append(merged, e)
			continue
		}
		if _, warned := a.warnedIssuers.LoadOrStore(e.Name, true); !warned {
			observability.GetLogEntry(r).Entry.WithField("integration", e.Name).
				Warn("A trusted token issuer is set by both an integration definition and SUPATYPE_TRUSTED_TOKEN_ISSUERS; the definition is used")
		}
	}
	return merged
}

// refuseVerification answers a failed verification. A token no usable issuer matched, whose iss
// matches the issuer pattern of a definition that could not be used (its secret is not set), is
// answered 503 secret_missing so the caller retries; everything else is refused like any other bad
// token. The iss is read unverified and only picks the answer, never grants anything.
func (a *API) refuseVerification(r *http.Request, err error, unusable []conf.UnusableIssuer, raw string) error {
	var refusal *trustedtoken.Refusal
	if len(unusable) > 0 && errors.As(err, &refusal) && refusal.Reason == trustedtoken.ReasonNoIssuer {
		if names := unusableFor(unusable, trustedtoken.UnverifiedIssuer(raw)); len(names) > 0 {
			observability.GetLogEntry(r).Entry.WithFields(logrus.Fields{"integrations": strings.Join(names, ",")}).
				Warn("Token exchange could not use an integration definition")
			return apierrors.NewHTTPError(http.StatusServiceUnavailable, "secret_missing", "token exchange is not available for this integration yet")
		}
	}
	return a.refuseExchange(r, err)
}

// unusableFor names the unusable definitions whose issuer pattern the iss matches.
func unusableFor(unusable []conf.UnusableIssuer, iss string) []string {
	var names []string
	for _, u := range unusable {
		if re, err := conf.CompileIssuerPattern(u.Issuer); err == nil && re.MatchString(iss) {
			names = append(names, u.Name)
		}
	}
	return names
}
