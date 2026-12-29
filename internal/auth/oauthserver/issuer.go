package oauthserver

import (
	"net/http"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/customhost"
)

// IssuerFor is the issuer a client that sent r is talking to: the auth server on the verified custom
// domain the request arrived on, else the project's configured issuer. The metadata document, the
// authorization response and the ID token name it, and a client compares all three. An access token's
// iss stays the configured one on every domain, because the project's own services check it.
func IssuerFor(config *conf.GlobalConfiguration, r *http.Request) string {
	domains := customhost.Origins(config.OAuthServer.AllowedResources, config.API.ExternalURL)
	if origin := customhost.Origin(r, domains); origin != "" {
		return customhost.Issuer(origin)
	}
	return config.JWT.Issuer
}

// customIssuer is issuer when it is not the configured one, else "": an authorization stores only
// what the configuration does not already say.
func customIssuer(config *conf.GlobalConfiguration, issuer string) string {
	if issuer == config.JWT.Issuer {
		return ""
	}
	return issuer
}

// issuerOf is the issuer the client asked for authorization at. The consent that ends it can come from
// another host (Studio, or the project's own page), so it is read from the authorization.
func (s *Server) issuerOf(authorization *models.OAuthServerAuthorization) string {
	if authorization.Issuer != nil && *authorization.Issuer != "" {
		return *authorization.Issuer
	}
	return s.config.JWT.Issuer
}
