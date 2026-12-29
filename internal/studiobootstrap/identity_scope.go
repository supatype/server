package studiobootstrap

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/supatype/server/internal/data"
)

// IsIdentityDependent reports whether a rule's outcome varies by *who* is asking.
//
// A shared cache entry for such a table serves one caller's rows to everyone, so
// this is what decides whether a response may be cached under a scope that is not
// keyed by identity.
//
// Row-dependence is not the same question. `Lte<"published_at", Now>` varies by row
// and by time but not by caller, so a shared entry is fine for it. That is the whole
// point of allowing public caching on a published-content table.
func IsIdentityDependent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var r rule
	if err := json.Unmarshal(raw, &r); err != nil {
		// An unreadable rule is assumed to depend on identity. Guessing the other
		// way would share a cache entry across callers on the strength of a parse
		// failure.
		return true
	}
	return ruleIsIdentityDependent(&r)
}

func ruleIsIdentityDependent(r *rule) bool {
	switch r.Type {
	case "public", "private":
		return false

	// "Any authenticated user" distinguishes signed-in from anonymous, so a shared
	// entry could serve a member's view to a stranger.
	case "authenticated", "role", "owner":
		return true

	// Membership is per caller by construction.
	case "in", "exists":
		return true

	case "compare":
		return operandIsIdentityDependent(r.Left) || operandIsIdentityDependent(r.Right)

	case "nullCheck":
		return operandIsIdentityDependent(r.Operand)

	case "any", "all":
		for i := range r.Rules {
			if ruleIsIdentityDependent(&r.Rules[i]) {
				return true
			}
		}
		return false

	case "not":
		return r.Rule != nil && ruleIsIdentityDependent(r.Rule)

	default:
		// Unrecognised rules are treated as identity-dependent for the same reason
		// an unreadable one is.
		return true
	}
}

func operandIsIdentityDependent(o *operand) bool {
	if o == nil {
		return false
	}
	switch o.Kind {
	case "authUid", "authRole", "claim":
		return true
	default:
		// Columns, literals and the temporal operands are the same for every caller.
		return false
	}
}

// identityScopeTTL bounds how stale the table classification may be.
//
// Short, because it gates a cache-sharing decision: a schema push that makes a
// table identity-dependent should stop shared caching promptly. Not zero, because
// this is consulted on a request path and the answer changes only on push.
const identityScopeTTL = 30 * time.Second

var identityScope = classification[map[string]bool]{ttl: identityScopeTTL}

// IdentityScopedTables returns the tables whose results vary by caller, either
// because of the read rule or because the model is tenanted.
//
// The second result is false when the classification could not be determined. The
// caller must then treat every table as identity-scoped, because "we could not
// check" is not a reason to start sharing responses between users.
func IdentityScopedTables(ctx context.Context, resources *data.Resources) (map[string]bool, bool) {
	return identityScope.get(ctx, resources, identityScopedTablesFromAST)
}

// identityScopedTablesFromAST is the pure half: snapshot bytes in, classification out.
func identityScopedTablesFromAST(raw []byte) (map[string]bool, error) {
	var shape astShape
	if err := json.Unmarshal(raw, &shape); err != nil {
		return nil, err
	}

	tables := make(map[string]bool, len(shape.Models))
	for _, m := range shape.Models {
		table := m.Annotations.DB.TableName
		if table == "" {
			table = m.Name
		}
		// A tenanted model is caller-dependent even when its read rule is public
		// or absent, because tenant policy scopes the rows the rule can see.
		tables[table] = modelIsTenanted(m.Options.Tenanted) ||
			IsIdentityDependent(m.Annotations.Platform.Access["read"]) ||
			hasRestrictedField(m.Annotations.Platform.Access["fields"])
	}
	return tables, nil
}

// hasRestrictedField reports whether any column has a read rule other than
// public. Such a column is masked for some callers and not for others (a private
// one is still read by roles that bypass masking), so the table's responses
// differ by caller. Unreadable field rules count as restricted.
func hasRestrictedField(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var fields map[string]struct {
		Read json.RawMessage `json:"read"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return true
	}
	for _, field := range fields {
		if len(field.Read) > 0 && !isPublicRule(field.Read) {
			return true
		}
	}
	return false
}

// modelIsTenanted reads a model's options.tenanted. An absent, null or false
// value is not tenanted. Any other non-empty value is a tenancy declaration
// whose shape this package does not model, so it is treated as tenanted rather
// than guessed absent.
func modelIsTenanted(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "false" {
		return false
	}
	var flag bool
	if err := json.Unmarshal(raw, &flag); err == nil {
		return flag
	}
	return true
}
