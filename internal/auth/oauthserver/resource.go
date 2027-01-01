package oauthserver

import (
	"fmt"
	"slices"
	"strings"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/tokens"
	"github.com/supatype/server/internal/conf"
)

// oAuth2ErrorInvalidTarget is the RFC 8707 error for a resource the server will not issue tokens for.
const oAuth2ErrorInvalidTarget = "invalid_target"

// oAuth2ErrorInvalidScope is the RFC 6749 error for a scope the server cannot grant.
const oAuth2ErrorInvalidScope = "invalid_scope"

// authorizeError is a refused authorize request that names the OAuth error code to redirect with.
type authorizeError struct {
	code    string
	message string
}

func (e *authorizeError) Error() string { return e.message }

// checkResourceAllowed is the allow-list step of checkResource. It refuses a resource that is not in
// the list. An empty list allows any resource, so deployments that never configured one keep their behaviour.
func checkResourceAllowed(resource string, allowed []string) error {
	if resource == "" || len(allowed) == 0 {
		return nil
	}
	for _, a := range allowed {
		if strings.TrimSpace(a) == resource {
			return nil
		}
	}
	return &authorizeError{code: oAuth2ErrorInvalidTarget, message: fmt.Sprintf("resource %q is not allowed", resource)}
}

// checkResourceRequired refuses a request that names no resource, or names the user audience, on an
// instance with a resource policy. A token with no resource carries the user audience, which the
// gateway, auth API and PostgREST accept, so a client that could reach it would get a user token
// outside every scope the policy sets. Instances with no policy keep today's behaviour.
func checkResourceRequired(resource, userAud string, cfg *conf.OAuthServerConfiguration) error {
	if !cfg.HasResourcePolicy() || tokens.NamesResource(userAud, &resource) {
		return nil
	}
	if resource == "" {
		return &authorizeError{code: oAuth2ErrorInvalidTarget, message: "resource is required: this server issues tokens only for an allowed resource"}
	}
	return &authorizeError{code: oAuth2ErrorInvalidTarget, message: fmt.Sprintf("resource %q is not allowed", resource)}
}

// checkResource is the whole resource check at authorize: on an instance with a resource policy the
// resource must be present and must not be the user audience, and whenever an allow-list is set it
// must be on it. The steps run in that order so the first reason a request fails is the one reported.
func checkResource(resource, userAud string, cfg *conf.OAuthServerConfiguration) error {
	if err := checkResourceRequired(resource, userAud, cfg); err != nil {
		return err
	}
	return checkResourceAllowed(resource, cfg.AllowedResources)
}

// checkOpenIDSigning refuses the openid scope when the project signs with a shared secret. An ID
// token needs an asymmetric key, so the request would otherwise succeed up to the consent screen and
// fail with a 500 at the token exchange. A signing key that cannot be read is refused the same way.
func checkOpenIDSigning(scope string, jwtConfig *conf.JWTConfiguration) error {
	if !models.HasScope(models.ParseScopeString(scope), models.ScopeOpenID) {
		return nil
	}
	shared, err := conf.SignsWithSharedSecret(jwtConfig)
	if err == nil && !shared {
		return nil
	}
	return &authorizeError{
		code:    oAuth2ErrorInvalidScope,
		message: "the openid scope is not available: this project signs tokens with a shared secret (HS256), and ID tokens need an asymmetric signing key",
	}
}

// GrantableMCPScopes are the MCP scopes authorize can grant on a server with this configuration: a
// resource with a scope policy grants what the policy lists, and an app MCP resource without one
// grants read and write. With no allow-list any app MCP resource of the project is accepted.
func GrantableMCPScopes(cfg *conf.OAuthServerConfiguration) []string {
	appScopes := []string{models.ScopeMCPRead, models.ScopeMCPWrite}
	if len(cfg.AllowedResources) == 0 {
		return appScopes
	}
	var granted []string
	for _, resource := range cfg.AllowedResources {
		resource = strings.TrimSpace(resource)
		if p, ok := scopePolicyFor(cfg.ResourceScopes, resource); ok {
			granted = append(granted, p.base...)
		} else if isAppMCPResource(resource) {
			granted = append(granted, appScopes...)
		}
	}
	all := []string{models.ScopeMCPRead, models.ScopeMCPWrite, models.ScopeMCPDeploy}
	return slices.DeleteFunc(all, func(scope string) bool { return !models.HasScope(granted, scope) })
}
