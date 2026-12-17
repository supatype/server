package integrations

import (
	"maps"
	"slices"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/integrations/spec"
)

// TrustedIssuers builds the token exchange issuers the served definitions describe: one entry per
// definition with a signIn block, and one per secret value while a secret is being rotated (the
// verifier tries them in order). It is read on every token exchange and holds nothing between
// calls. A definition that cannot become an entry, because a secret is not set or the entry would
// not validate, is left out and named in the second result. A log line names the integration and
// the reason, never a secret value.
func (k *SignIn) TrustedIssuers() (conf.TrustedTokenIssuers, []conf.UnusableIssuer) {
	src := k.src.Load()
	if src == nil {
		return nil, nil
	}
	set := src.set()
	if set == nil {
		return nil, nil
	}
	var (
		entries  conf.TrustedTokenIssuers
		unusable []conf.UnusableIssuer
	)
	for _, name := range slices.Sorted(maps.Keys(set.Integrations)) {
		it := set.Integrations[name]
		if it.SignIn == nil {
			continue
		}
		built, err := issuerEntries(it, src.secrets)
		for i := 0; err == nil && i < len(built); i++ {
			// One at a time: a rotation gives two entries of one name, which Validate on the list refuses.
			one := conf.TrustedTokenIssuers{built[i]}
			err = one.Validate()
		}
		if err != nil {
			k.log.WithFields(logrus.Fields{"integration": name}).WithError(err).Warn("a sign-in definition cannot be used for token exchange")
			unusable = append(unusable, conf.UnusableIssuer{Name: name, Issuer: it.SignIn.Issuer})
			continue
		}
		entries = append(entries, built...)
	}
	return entries, unusable
}

// issuerEntries turns one definition's signIn block into entries for the token verifier.
func issuerEntries(it spec.Integration, secrets spec.Secrets) (conf.TrustedTokenIssuers, error) {
	s := it.SignIn
	audience, err := s.Audience.Resolve(secrets)
	if err != nil {
		return nil, err
	}
	base := conf.TrustedTokenIssuer{
		Name: it.Name, Alg: s.Verify.Alg, JWKSURL: s.Verify.JWKSURL, Issuer: s.Issuer, Audience: audience,
		Subject: slices.Clone(s.Subject), Tenant: s.Tenant, TenantPattern: it.TenantPattern,
		Claims: maps.Clone(s.Claims), FixedClaims: maps.Clone(s.FixedClaims),
		ClockSkewSeconds: s.LeewaySeconds, SessionLifetimeSeconds: s.SessionLifetimeSeconds,
	}
	if s.Verify.Secret == nil {
		return conf.TrustedTokenIssuers{base}, nil
	}
	values, err := s.Verify.Secret.Values(secrets)
	if err != nil {
		return nil, err
	}
	out := make(conf.TrustedTokenIssuers, 0, len(values))
	for _, v := range values {
		e := base
		e.Secret = v
		out = append(out, e)
	}
	return out, nil
}
