package oauthserver

import (
	"fmt"
	"strings"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/origins"
)

// orgScopePrefix starts a scope that names one organisation, org:<uuid>. A person adds these at
// consent; a client never asks for one.
const orgScopePrefix = "org:"

// scopePolicy is what one resource accepts, read from SUPATYPE_OAUTH_SERVER_RESOURCE_SCOPES: the
// base scopes it lists, in order, and whether it takes organisation scopes (the org:* marker).
type scopePolicy struct {
	base      []string
	takesOrgs bool
}

// newScopePolicy reads a configured scope list. The marker is never a scope of the policy, only a
// flag on it.
func newScopePolicy(entries []string) scopePolicy {
	var p scopePolicy
	for _, e := range entries {
		if e == conf.OrgScopeMarker {
			p.takesOrgs = true
			continue
		}
		p.base = append(p.base, e)
	}
	return p
}

// scopePolicyFor is the policy of resource, if it has one. The resource is compared as the app MCP
// compares one (case, default port, trailing slash), so spelling it differently does not step
// outside its policy.
func scopePolicyFor(policies conf.ResourceScopes, resource string) (scopePolicy, bool) {
	want, ok := origins.Resource(resource)
	if !ok {
		return scopePolicy{}, false
	}
	for listed, entries := range policies {
		if got, ok := origins.Resource(listed); ok && got == want {
			return newScopePolicy(entries), true
		}
	}
	return scopePolicy{}, false
}

// defaultScope is what an authorize request that names no scope gets: every listed base scope.
func (p scopePolicy) defaultScope() string {
	return strings.Join(p.base, " ")
}

// allows reports whether scope is one of the policy's base scopes.
func (p scopePolicy) allows(scope string) bool {
	return models.HasScope(p.base, scope)
}

// checkRequested refuses an authorize request that names a scope the policy does not list. An org:
// scope is never listed, so a client cannot ask for one: they are added at consent only.
func (p scopePolicy) checkRequested(scope string) error {
	scopes := models.ParseScopeString(scope)
	if len(scopes) == 0 {
		return invalidScope("scope parameter cannot be empty")
	}
	for _, s := range scopes {
		if strings.HasPrefix(s, orgScopePrefix) {
			return invalidScope(fmt.Sprintf("scope %s cannot be requested: organisations are chosen when the person approves", s))
		}
		if !p.allows(s) {
			return invalidScope(fmt.Sprintf("unsupported scope: %s", s))
		}
	}
	return nil
}

func invalidScope(message string) *authorizeError {
	return &authorizeError{code: oAuth2ErrorInvalidScope, message: message}
}

// resolveAuthorizeScope is the scope an authorize request carries, or the reason it is refused. A
// resource with a policy takes the policy's default and accepts the policy's scopes. Every other
// resource is judged as it always was.
func resolveAuthorizeScope(cfg *conf.OAuthServerConfiguration, requested, resource string) (string, error) {
	if p, ok := scopePolicyFor(cfg.ResourceScopes, resource); ok {
		if requested == "" {
			requested = p.defaultScope()
		}
		return requested, p.checkRequested(requested)
	}
	scope := effectiveScope(requested, resource, cfg.DefaultScope)
	return scope, validateScopesForResource(scope, resource)
}
