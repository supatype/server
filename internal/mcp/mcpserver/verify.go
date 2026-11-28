package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/supatype/server/internal/studioauth"
)

// verifyPath is the gateway route that verifies a Studio caller: the token's
// signature against the project's own secret, the Kong tenant signature, and
// the caller's Studio membership.
const verifyPath = "/studio/auth/verify"

// Bounds on the verify call. It runs before every MCP request, so a slow or
// chatty gateway is cut off quickly rather than holding the request.
const (
	DefaultVerifyTimeout = 5 * time.Second
	DefaultVerifyMaxBody = 64 << 10
)

// What the gateway's answer can come to besides a verified caller.
var (
	// ErrTokenRefused is a token the gateway did not accept, or one whose
	// subject does not match the gateway's answer. It is a 401 with the metadata
	// challenge, so the client signs in again.
	ErrTokenRefused = errors.New("the project's gateway did not accept the token")
	// ErrGatewayUnavailable is any answer that is neither a verified caller nor
	// a clear refusal. It is a 503: the request is refused, never allowed.
	ErrGatewayUnavailable = errors.New("the project's gateway could not verify the caller")
)

// CallerVerifier confirms an Identity with the project's gateway and returns
// the Caller it verified to.
type CallerVerifier interface {
	Verify(ctx context.Context, id Identity) (Caller, error)
}

// verifyAnswer is the part of the gateway's verify answer this service reads.
type verifyAnswer struct {
	Allowed     bool                          `json:"allowed"`
	Role        string                        `json:"role"`
	Sub         string                        `json:"sub"`
	Permissions *studioauth.StudioPermissions `json:"permissions"`
}

// GatewayVerifier asks the project's gateway to verify a caller, with the
// caller's own token and the Kong tenant headers the request carried. The
// gateway holds the project's secret and its membership list, so this service
// holds neither.
type GatewayVerifier struct {
	// Upstream makes the call. An HTTPUpstream with a short Timeout and a small
	// MaxBody is right.
	Upstream Upstream
}

// Verify returns the caller the gateway verified. Every failure refuses: a 401
// from the gateway is ErrTokenRefused, a 403 is ErrNotMember, and anything else
// is ErrGatewayUnavailable.
func (v GatewayVerifier) Verify(ctx context.Context, id Identity) (Caller, error) {
	resp, err := v.Upstream.Do(ctx, UpstreamRequest{
		Gateway: id.Gateway, TenantHeaders: id.TenantHeaders, Token: id.Token,
		Method: http.MethodGet, Path: verifyPath,
	})
	if err != nil {
		if down := gatewayDown(err); down != nil {
			return Caller{}, down
		}
		return Caller{}, fmt.Errorf("%w: %v", ErrGatewayUnavailable, redact(err.Error(), id.Token))
	}
	switch resp.Status {
	case http.StatusOK:
		return callerFrom(id, resp.Body)
	case http.StatusUnauthorized:
		return Caller{}, ErrTokenRefused
	case http.StatusForbidden:
		return Caller{}, ErrNotMember
	}
	return Caller{}, fmt.Errorf("%w: it answered %d", ErrGatewayUnavailable, resp.Status)
}

// callerFrom reads the gateway's 200. The role and capability set are taken as
// the gateway gave them and never derived here, so the service and Studio can
// never disagree about what a role may do.
func callerFrom(id Identity, body []byte) (Caller, error) {
	var a verifyAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return Caller{}, fmt.Errorf("%w: unreadable answer", ErrGatewayUnavailable)
	}
	if !a.Allowed || a.Permissions == nil || strings.TrimSpace(a.Role) == "" {
		return Caller{}, fmt.Errorf("%w: the answer did not admit the caller", ErrGatewayUnavailable)
	}
	if a.Sub != id.Sub {
		return Caller{}, fmt.Errorf("%w: the gateway verified a different subject", ErrTokenRefused)
	}
	return Caller{Identity: id, Role: a.Role, Perms: *a.Permissions}, nil
}

// redact removes the caller's token from text, in case something echoed it.
func redact(text, token string) string {
	if token == "" {
		return text
	}
	return strings.ReplaceAll(text, token, "[redacted]")
}
