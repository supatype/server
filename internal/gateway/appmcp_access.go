package gateway

import (
	"slices"
	"strings"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
)

// toolAllowed judges a custom tool's access rule against the caller (spec 7.1 step 3). A tool has no
// record, so only the rules that need none exist: public, logged_in, role, and any, all and not of those.
// A rule this gateway does not know, or one with nothing to judge, refuses: an unreadable rule must never
// turn into a grant, and `not` of an unreadable rule must not either.
func toolAllowed(rule proxy.AppMCPAccess, c appCaller) bool {
	allowed, readable := judge(rule, c)
	return allowed && readable
}

// judge is the verdict of a rule, and whether the rule could be read at every level.
func judge(rule proxy.AppMCPAccess, c appCaller) (allowed, readable bool) {
	switch rule.Kind {
	case proxy.AccessPublic:
		return true, true
	case proxy.AccessLoggedIn:
		return c.sub != "", true
	case proxy.AccessRole:
		return len(rule.Roles) > 0 && slices.Contains(rule.Roles, callerRole(c.claims)), true
	case proxy.AccessAny:
		return judgeAll(rule.Rules, c, false)
	case proxy.AccessAll:
		return judgeAll(rule.Rules, c, true)
	case proxy.AccessNot:
		if rule.Rule == nil {
			return false, false
		}
		inner, ok := judge(*rule.Rule, c)
		return !inner, ok
	}
	return false, false
}

// judgeAll folds the rules: every one must allow when every is set, one is enough otherwise. An empty
// list is unreadable rather than vacuously true.
func judgeAll(rules []proxy.AppMCPAccess, c appCaller, every bool) (allowed, readable bool) {
	if len(rules) == 0 {
		return false, false
	}
	allowed, readable = every, true
	for _, r := range rules {
		ok, valid := judge(r, c)
		readable = readable && valid
		if every {
			allowed = allowed && ok
		} else {
			allowed = allowed || ok
		}
	}
	return allowed, readable
}

// callerRole is the application role of the caller as the database's auth.role() reads it:
// app_metadata.role when it is set, else the token's own role claim.
func callerRole(claims jwt.MapClaims) string {
	if meta, ok := claims["app_metadata"].(map[string]any); ok {
		if role, _ := meta["role"].(string); strings.TrimSpace(role) != "" {
			return role
		}
	}
	role, _ := claims["role"].(string)
	return role
}
