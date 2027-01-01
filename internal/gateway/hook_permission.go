package gateway

import (
	"encoding/json"
	"net/http"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/studiobootstrap"
)

// accessOperation names a write as the schema's access rules do.
var accessOperation = map[modelhooks.Operation]string{
	modelhooks.OpInsert: "create",
	modelhooks.OpUpdate: "update",
	modelhooks.OpDelete: "delete",
}

// refuseHookedWrite answers a write to a hooked table that the database would refuse whatever the row.
// A before hook runs ahead of the database, so without this a stranger's request reached it, and a hook
// that calls another service acted for them before the write was refused.
//
// Only the certain cases are answered: a token the database does not accept, and a rule that no row can
// satisfy for this caller. Nil where the server has no secret or database to tell by.
func refuseHookedWrite(d *Deps) func(*http.Request, string, modelhooks.Operation) *modelhooks.Refusal {
	secrets := d.Config.JWTSecrets()
	if secrets.Empty() || !d.Resources.HasDatabase() {
		return nil
	}
	return func(req *http.Request, table string, op modelhooks.Operation) *modelhooks.Refusal {
		claims, err := modelhooks.VerifiedClaims(req, secrets)
		if err != nil {
			return writeRefusal(http.StatusUnauthorized, "PGRST301", "The token is not valid or has expired")
		}
		role := databaseRole(claims)
		if (role != "anon" && role != "authenticated") || modelhooks.IsStudioWrite(req) {
			// The service role, or a role of the project's own, whose rights are not in the schema.
			return nil
		}
		operation := accessOperation[op]
		if !studiobootstrap.WriteDenied(req.Context(), d.Resources, table, operation, ruleCaller(claims)) {
			return nil
		}
		status := http.StatusForbidden
		if role == "anon" {
			status = http.StatusUnauthorized
		}
		return writeRefusal(status, "42501", "You do not have permission to "+operation+" rows in "+table)
	}
}

// databaseRole is the role PostgREST runs the request as.
func databaseRole(claims jwt.MapClaims) string {
	if role, _ := claims["role"].(string); role != "" {
		return role
	}
	return "anon"
}

func ruleCaller(claims jwt.MapClaims) studiobootstrap.Caller {
	sub, _ := claims["sub"].(string)
	role := callerRole(claims)
	if role == "" {
		role = "anon"
	}
	return studiobootstrap.Caller{UserID: sub, AppRole: role, Claims: claims}
}

// writeRefusal is a refusal in the shape of PostgREST's errors, which clients already read.
func writeRefusal(status int, code, message string) *modelhooks.Refusal {
	// Strings and nils always encode.
	body, _ := json.Marshal(map[string]any{"code": code, "message": message, "details": nil, "hint": nil})
	return &modelhooks.Refusal{Status: status, Body: body}
}
