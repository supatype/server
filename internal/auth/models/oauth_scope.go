package models

import "strings"

// OAuth/OIDC scope constants
const (
	ScopeOpenID  = "openid"
	ScopeEmail   = "email"
	ScopeProfile = "profile"
	ScopePhone   = "phone"
)

// SupportedOAuthScopes defines all OAuth/OIDC scopes supported by the server
var SupportedOAuthScopes = []string{
	ScopeOpenID,
	ScopeProfile,
	ScopeEmail,
	ScopePhone,
}

// IsSupportedScope checks if a scope is in the supported scopes list
func IsSupportedScope(scope string) bool {
	return HasScope(SupportedOAuthScopes, scope)
}

// ParseScopeString parses a space-separated scope string into a slice
func ParseScopeString(scopeString string) []string {
	if scopeString == "" {
		return []string{}
	}
	scopes := strings.Split(strings.TrimSpace(scopeString), " ")
	var result []string
	for _, scope := range scopes {
		if strings.TrimSpace(scope) != "" {
			result = append(result, strings.TrimSpace(scope))
		}
	}
	// Always return empty slice instead of nil for consistency
	if result == nil {
		return []string{}
	}
	return result
}

// HasScope checks if the given scope list includes a specific scope
func HasScope(scopes []string, scope string) bool {
	for _, s := range scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// HasAllScopes checks if the granted scopes include all of the requested scopes
func HasAllScopes(grantedScopes, requestedScopes []string) bool {
	grantedSet := make(map[string]bool)
	for _, scope := range grantedScopes {
		grantedSet[scope] = true
	}

	for _, requestedScope := range requestedScopes {
		if !grantedSet[requestedScope] {
			return false
		}
	}
	return true
}

// Scopes of the app MCP resource. They are accepted only when the authorization names an app MCP
// resource, so they are not in SupportedOAuthScopes.
const (
	ScopeMCPRead  = "mcp:read"
	ScopeMCPWrite = "mcp:write"
	// ScopeMCPDeploy is the platform MCP scope that allows schema, function and site deploy tools.
	// It is not an app MCP scope: only a platform MCP resource may ask for it.
	ScopeMCPDeploy = "mcp:deploy"
)

// IsMCPScope reports whether scope is one of the app MCP scopes.
func IsMCPScope(scope string) bool {
	return scope == ScopeMCPRead || scope == ScopeMCPWrite
}

// ResourceScopesWithoutIDToken are the scopes accepted for a resource that is not the app MCP, less
// openid. Asking for openid makes the token endpoint mint an ID token, which a project that signs
// with a shared secret cannot do, so a resource that advertises scopes leaves it out. It is built from
// SupportedOAuthScopes, so the list cannot drift from what the authorization server accepts.
func ResourceScopesWithoutIDToken() []string {
	scopes := make([]string, 0, len(SupportedOAuthScopes))
	for _, scope := range SupportedOAuthScopes {
		if scope != ScopeOpenID {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}
