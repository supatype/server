package oauthserver

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/origins"
	"github.com/supatype/server/internal/utilities"
)

// oAuth2ErrorUnauthorizedClient is the RFC 6749 error for a client that may not use this grant.
const oAuth2ErrorUnauthorizedClient = "unauthorized_client"

// appMCPPath is the path of the app MCP resource. The Studio MCP is "/mcp" and takes no mcp scopes.
const appMCPPath = "/mcp/v1"

// isAppMCPResource reports whether resource names an app MCP endpoint, whatever host it is on.
func isAppMCPResource(resource string) bool {
	if resource == "" {
		return false
	}
	u, err := url.Parse(resource)
	if err != nil {
		return false
	}
	return strings.TrimRight(u.Path, "/") == appMCPPath
}

// effectiveScope is the scope an authorization carries. A request for the app MCP that names no
// scope gets read only. Every other request keeps the configured default.
func effectiveScope(requested, resource, defaultScope string) string {
	if requested != "" {
		return requested
	}
	if isAppMCPResource(resource) {
		return models.ScopeMCPRead
	}
	return defaultScope
}

// validateScopesForResource accepts mcp:read and mcp:write, and nothing else, for the app MCP
// resource. For every other resource the supported OAuth scopes apply, which do not include them.
func validateScopesForResource(scope, resource string) error {
	if !isAppMCPResource(resource) {
		return validateScopeList(scope, models.IsSupportedScope)
	}
	return validateScopeList(scope, models.IsMCPScope)
}

func validateScopeList(scopeString string, supported func(string) bool) error {
	if scopeString == "" {
		return fmt.Errorf("scope parameter is required")
	}
	scopes := models.ParseScopeString(scopeString)
	if len(scopes) == 0 {
		return fmt.Errorf("scope parameter cannot be empty")
	}
	for _, scope := range scopes {
		if !supported(scope) {
			return fmt.Errorf("unsupported scope: %s", scope)
		}
	}
	return nil
}

// resourceListed reports whether resource is one of the configured resources. Both sides are
// normalised (case, default port, trailing slash), so spelling a listed resource differently does not
// walk around the switch. The app surface is judged as one: when any app MCP resource is listed, the
// app MCP on every host of the project is.
func resourceListed(resource string, listed []string) bool {
	if resource == "" {
		return false
	}
	want, wantOK := origins.Resource(resource)
	for _, l := range listed {
		if strings.TrimSpace(l) == resource {
			return true
		}
		if got, ok := origins.Resource(l); ok && wantOK && got == want {
			return true
		}
		if isAppMCPResource(resource) && isAppMCPResource(l) {
			return true
		}
	}
	return false
}

// checkDynamicRegistrationResource refuses a dynamic registration that names a resource the
// developer switched dynamic registration off for.
func checkDynamicRegistrationResource(resource string, listed []string) error {
	if !resourceListed(resource, listed) {
		return nil
	}
	return fmt.Errorf("dynamic client registration is disabled for this resource, ask the app's developer to register your client")
}

// checkClientMayUseResource keeps the registration switch from being walked around: a dynamic
// registration request carries no resource in RFC 7591, so a self-registered client is also refused
// when it asks to authorize against a resource that has dynamic registration switched off. A
// metadata document client never went through the registration endpoint, so the switch does not
// apply to it.
func checkClientMayUseResource(client *models.OAuthServerClient, resource string, listed []string) error {
	if !resourceListed(resource, listed) || clientVerified(client) ||
		client.RegistrationType == models.OAuthServerRegistrationMetadataDocument {
		return nil
	}
	return &authorizeError{
		code:    oAuth2ErrorUnauthorizedClient,
		message: "this client registered itself, and the resource does not accept self-registered clients",
	}
}

// clientVerified is true for a client an administrator registered, false for a self-registered one.
// The approval page shows the second kind as unverified.
func clientVerified(client *models.OAuthServerClient) bool {
	return client.RegistrationType == models.OAuthServerRegistrationManual
}

// authorizationPageFor is the approval page for a resource: its own entry, else the
// AuthorizationPath fallback. The second result is false when neither is configured.
func (s *Server) authorizationPageFor(resource string) (string, bool) {
	if page := strings.TrimSpace(s.config.OAuthServer.AuthorizationPages[resource]); resource != "" && page != "" {
		return page, true
	}
	page := strings.TrimSpace(s.config.OAuthServer.AuthorizationPath)
	return page, page != ""
}

// hasAuthorizationPage reports whether a request for resource has somewhere to send the user.
func (s *Server) hasAuthorizationPage(resource string) bool {
	_, ok := s.authorizationPageFor(resource)
	return ok
}

// absoluteHTTPPage parses page and returns it when it is an absolute http(s) URL.
func absoluteHTTPPage(page string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(page))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, false
	}
	return u, true
}

// newClientDetails is the client as an approval page or grant list shows it.
func newClientDetails(c *models.OAuthServerClient) ClientDetailsResponse {
	return ClientDetailsResponse{
		ID:               clientIDOf(c),
		Name:             utilities.StringValue(c.ClientName),
		URI:              utilities.StringValue(c.ClientURI),
		LogoURI:          utilities.StringValue(c.LogoURI),
		Verified:         clientVerified(c),
		RegistrationType: c.RegistrationType,
	}
}

// clientIDOf is the client_id the client itself uses: the metadata document URL for a metadata
// document client, the row UUID for any other.
func clientIDOf(c *models.OAuthServerClient) string {
	if c.MetadataURL != nil && *c.MetadataURL != "" {
		return *c.MetadataURL
	}
	return c.ID.String()
}
