package oauthserver

import (
	"fmt"
	"strings"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/origins"
	"github.com/supatype/server/internal/utilities"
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

// maxGrantedScopeLength is the most a grant's scope can hold: the oauth_consents.scopes column
// takes 2048 characters, and the consent is stored with the granted scope.
const maxGrantedScopeLength = 2048

// mayAutoApprove reports whether a repeat authorize for resource may be approved from an earlier
// consent. A resource with a scope policy never is: the person chooses organisations each time, and
// a stored consent from before could not say which.
func mayAutoApprove(policies conf.ResourceScopes, resource string) bool {
	_, hasPolicy := scopePolicyFor(policies, resource)
	return !hasPolicy
}

// grantedScope is the scope an approval grants for a resource with this policy, from the scope the
// authorization requested and the scope the person chose at consent (nil when the body had none).
//
// The chosen base scopes must be a non-empty subset of the requested ones, so a person can drop
// mcp:write but cannot add anything. When the policy takes organisations the choice must name at
// least one, each a well formed id, and when it does not, none. This server does not check that the
// person belongs to those organisations: it has no knowledge of them. The caller, the platform's
// control plane, makes that check with the person's session before it calls consent.
func (p scopePolicy) grantedScope(requested string, chosen *string) (string, error) {
	if chosen == nil {
		return p.grantWithoutChoice(requested)
	}
	base, orgs := splitChoice(*chosen)
	base, err := narrowBase(models.ParseScopeString(requested), base)
	if err != nil {
		return "", err
	}
	orgs, err = checkOrgs(orgs, p.takesOrgs)
	if err != nil {
		return "", err
	}
	granted := strings.Join(append(base, orgs...), " ")
	if len(granted) > maxGrantedScopeLength {
		return "", fmt.Errorf("too many organisations: the grant would be %d characters, the most it can hold is %d", len(granted), maxGrantedScopeLength)
	}
	return granted, nil
}

// grantWithoutChoice is an approval that sent no scope: what was asked is granted, unless the policy
// takes organisations, which have no safe default.
func (p scopePolicy) grantWithoutChoice(requested string) (string, error) {
	if p.takesOrgs {
		return "", errChooseOrganisations
	}
	return requested, nil
}

var errChooseOrganisations = fmt.Errorf("choose at least one organisation: send a scope with an org:<id> for each")

// splitChoice separates a chosen scope string into its base scopes and its org: scopes.
func splitChoice(chosen string) (base, orgs []string) {
	for _, s := range models.ParseScopeString(chosen) {
		if strings.HasPrefix(s, orgScopePrefix) {
			orgs = append(orgs, strings.TrimPrefix(s, orgScopePrefix))
		} else {
			base = append(base, s)
		}
	}
	return base, orgs
}

// narrowBase keeps the requested base scopes the person chose, in the order they were requested. It
// refuses a choice that adds a scope, and one that leaves none.
func narrowBase(requested, chosen []string) ([]string, error) {
	for _, s := range chosen {
		if !models.HasScope(requested, s) {
			return nil, fmt.Errorf("scope %s was not requested, so it cannot be granted", s)
		}
	}
	var kept []string
	for _, s := range requested {
		if models.HasScope(chosen, s) && !models.HasScope(kept, s) {
			kept = append(kept, s)
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("grant at least one of the requested scopes")
	}
	return kept, nil
}

// checkOrgs returns the chosen organisation scopes: each id a well formed UUID in its canonical
// lower case form, duplicates dropped. A policy that takes organisations needs at least one, and a
// policy that does not takes none.
func checkOrgs(ids []string, takesOrgs bool) ([]string, error) {
	if !takesOrgs {
		if len(ids) > 0 {
			return nil, fmt.Errorf("this resource does not take organisation scopes")
		}
		return nil, nil
	}
	var scopes []string
	for _, id := range ids {
		scope, err := orgScope(id)
		if err != nil {
			return nil, err
		}
		if !models.HasScope(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 {
		return nil, errChooseOrganisations
	}
	return scopes, nil
}

// orgScope is the scope for one organisation id, which must be a UUID written with hyphens.
func orgScope(id string) (string, error) {
	u, err := uuid.FromString(id)
	if err != nil || len(id) != len(u.String()) {
		return "", fmt.Errorf("%q is not an organisation id: it must be a UUID", id)
	}
	return orgScopePrefix + u.String(), nil
}

// scopeToGrant is the scope an approval of auth grants. A resource with a policy takes the person's
// choice; any other resource takes none, and refuses one so that a narrowing the person asked for is
// never ignored.
func (s *Server) scopeToGrant(auth *models.OAuthServerAuthorization, chosen *string) (string, error) {
	p, ok := scopePolicyFor(s.config.OAuthServer.ResourceScopes, utilities.StringValue(auth.Resource))
	if !ok {
		if chosen != nil {
			return "", fmt.Errorf("this resource does not take a scope at consent")
		}
		return auth.Scope, nil
	}
	return p.grantedScope(auth.Scope, chosen)
}

// applyGrantedScope rewrites the authorization's scope to what the approval grants, before it is
// approved, when that differs from what was requested.
func (s *Server) applyGrantedScope(tx *storage.Connection, auth *models.OAuthServerAuthorization, chosen *string) error {
	granted, err := s.scopeToGrant(auth, chosen)
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", err.Error())
	}
	if granted == auth.Scope {
		return nil
	}
	if err := auth.SetScope(tx, granted); err != nil {
		return apierrors.NewInternalServerError("error setting the granted scope").WithInternalError(err)
	}
	return nil
}
