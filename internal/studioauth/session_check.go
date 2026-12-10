package studioauth

import (
	"context"
	"errors"
	"net/http"
	"strings"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
)

// ErrSessionEnded is what a SessionCheck returns for a session that no longer
// admits its token: the row is gone (signed out, revoked, user deleted) or it has
// failed the validity check (timebox, inactivity, low AAL).
var ErrSessionEnded = errors.New("studioauth: session ended")

// SessionCheck reports whether the session a token was issued for is still live.
// It returns nil for a live session, ErrSessionEnded for one that is not, and any
// other error when the answer could not be established, which is refused as
// unavailable rather than admitted.
type SessionCheck func(ctx context.Context, sessionID string) error

// The refusals for a token whose session cannot vouch for it. The first is a 401
// so the client signs in again (or, for an OAuth client, refreshes and fails over
// to a fresh authorisation); the second is a 503 because nothing was decided.
const (
	msgSessionEnded       = "Session ended: sign in again"
	msgSessionUnavailable = "Session could not be verified"
)

// sessionRefusal checks the verified claims' session against c.SessionCheck. It
// returns nil when no check is configured or the session is live. Every user
// token carries a session_id and a hook cannot strip it, so a token without one
// is refused here.
func sessionRefusal(req *http.Request, c Config, claims jwt.MapClaims, sub string) *Result {
	if c.SessionCheck == nil || relayedCall(req, claims) {
		return nil
	}
	sessionID, _ := claims["session_id"].(string)
	if strings.TrimSpace(sessionID) == "" {
		return &Result{Allowed: false, Message: msgSessionEnded, Sub: sub}
	}
	err := c.SessionCheck(req.Context(), sessionID)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrSessionEnded):
		return &Result{Allowed: false, Message: msgSessionEnded, Sub: sub}
	default:
		return &Result{Allowed: false, Message: msgSessionUnavailable, Sub: sub}
	}
}

// relayedCall reports whether the token is one the control plane relayed for a person: its claims
// carry mcpproof.RelayClaim, and the gateway admitted this exact bearer as a proven relayed call on an
// MCP route (gateway/relayed_mcp.go). The marker alone admits nothing, and neither does the proof.
func relayedCall(req *http.Request, claims jwt.MapClaims) bool {
	marked, _ := claims[mcpproof.RelayClaim].(bool)
	return marked && mcpproof.Relayed(req.Context(), extractBearerToken(req))
}
