package conf

import (
	"fmt"
	"strings"

	"github.com/supatype/server/internal/origins"
)

// OrgScopePrefix starts a scope that names one organisation, org:<uuid>. A person adds these at
// consent; a client never asks for one.
const OrgScopePrefix = "org:"

// OrgScopeMarker, written in a resource's scope list, says the resource takes organisation scopes
// (org:<uuid>), which the person adds at consent. It is a marker in the policy and is never a scope
// a client asks for or a grant holds.
const OrgScopeMarker = OrgScopePrefix + "*"

// ResourceScopes maps an RFC 8707 resource URI to the scopes that resource accepts, and so to its
// consent policy. It is read from comma separated resource=scope|scope pairs, for example
//
//	https://mcp.example.com/mcp=mcp:read|mcp:write|org:*
//
// A resource URI has no query component, so the first "=" in a pair separates the two. A resource
// that is not listed is unaffected. Each list names at least one scope besides the marker.
type ResourceScopes map[string][]string

// Decode implements envconfig's Decoder.
func (p *ResourceScopes) Decode(value string) error {
	policies := ResourceScopes{}
	seen := map[string]string{}
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		resource, scopes, err := decodeResourceScopes(pair)
		if err != nil {
			return err
		}
		key, _ := origins.Resource(resource)
		if first, dup := seen[key]; dup {
			return fmt.Errorf("resource scopes name %q and %q, which are the same resource", first, resource)
		}
		seen[key] = resource
		policies[resource] = scopes
	}
	*p = policies
	return nil
}

// decodeResourceScopes reads one resource=scope|scope pair.
func decodeResourceScopes(pair string) (string, []string, error) {
	resource, list, ok := strings.Cut(pair, "=")
	resource, list = strings.TrimSpace(resource), strings.TrimSpace(list)
	if !ok || resource == "" || list == "" {
		return "", nil, fmt.Errorf("resource scopes %q must be written resource=scope|scope", pair)
	}
	if _, ok := origins.Resource(resource); !ok {
		return "", nil, fmt.Errorf("resource scopes %q: %q must be an absolute http or https URL with no query or fragment", pair, resource)
	}
	scopes, err := decodeScopeList(list)
	if err != nil {
		return "", nil, fmt.Errorf("resource scopes for %q: %w", resource, err)
	}
	return resource, scopes, nil
}

// decodeScopeList reads a | separated scope list: no blanks, no repeats, no scope with a space in
// it, no org: scope other than the marker, and at least one scope that is not the marker.
func decodeScopeList(list string) ([]string, error) {
	var scopes []string
	seen := map[string]bool{}
	base := 0
	for _, scope := range strings.Split(list, "|") {
		scope = strings.TrimSpace(scope)
		switch {
		case scope == "" || strings.ContainsAny(scope, " \t"):
			return nil, fmt.Errorf("scope list %q has an empty or malformed scope", list)
		case seen[scope]:
			return nil, fmt.Errorf("scope %q is listed twice", scope)
		case strings.HasPrefix(scope, OrgScopePrefix) && scope != OrgScopeMarker:
			return nil, fmt.Errorf("scope %q is not allowed: write %s to take organisation scopes", scope, OrgScopeMarker)
		}
		seen[scope] = true
		if scope != OrgScopeMarker {
			base++
		}
		scopes = append(scopes, scope)
	}
	if base == 0 {
		return nil, fmt.Errorf("scope list %q needs at least one scope besides %s", list, OrgScopeMarker)
	}
	return scopes, nil
}
