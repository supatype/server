package studioauth

import (
	"net/http"
	"testing"
)

// A caller the token did not identify gets 401, so a client signs in again; a caller
// it did identify, and who is still refused, gets 403. The MCP and Studio both read
// the status: on 403 neither asks the person to sign in, which is wrong for a token
// that was forged, signed with another project's secret, or carries no subject.
func TestRefusalStatusSeparatesUnidentifiedFromRefused(t *testing.T) {
	cases := []struct {
		name   string
		result Result
		want   int
	}{
		{"no token", Result{Message: "Authentication required"}, http.StatusUnauthorized},
		{"bad signature or expired", Result{Message: "Invalid or expired token"}, http.StatusUnauthorized},
		{"no subject", Result{Message: "Token missing subject claim"}, http.StatusUnauthorized},
		{"not a member", Result{Message: "You don't have permission to access the admin panel", Sub: "u1"}, http.StatusForbidden},
		{"unknown role", Result{Message: "Unrecognised Studio role \"x\": access denied", Role: "x", Sub: "u1"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := refusalStatus(tc.result); got != tc.want {
				t.Fatalf("refusalStatus = %d, want %d", got, tc.want)
			}
		})
	}
}
