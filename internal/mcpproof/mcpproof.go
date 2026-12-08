// Package mcpproof is how the project MCP proves to a project's gateway that a call carrying an
// MCP-audience token comes from the MCP itself and not from whoever holds the token
// (Decision-MCP-Token-Passthrough-2026-11-28, option A with an HMAC caller proof).
//
// Each project has its own MCP gateway key. On Supatype Cloud it is derived per tenant from a
// master, which only the shared MCP holds:
//
//	master = HKDF-SHA256(SUPATYPE_INTERNAL_HMAC_SECRET, info "mcp-gateway"), 32 bytes, base64url
//	key    = base64url(HMAC-SHA256(master bytes, tenant id))
//
// The control plane computes both (derived-hmac.ts), so a tenant gateway holds only its own key.
// On self-host the one key is a generated secret both containers read.
//
// The proof is an HMAC under the key over the method, the request target, the tenant, a timestamp
// and a hash of the bearer token, so it cannot be moved to another route, project or token, and it
// goes stale quickly.
package mcpproof

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Header carries the proof on a call from the MCP to a project's gateway.
const Header = "X-Supatype-MCP-Proof"

// MaxSkew is how far a proof's timestamp may be from the gateway's clock, either way.
const MaxSkew = 60 * time.Second

// version is the domain separator of the signed message. Change it on both sides together.
const version = "supatype-mcp-proof-v1"

// masterBytes is the length of a Cloud master, the HKDF output.
const masterBytes = 32

// ErrBadMaster is a master that is not 32 bytes of base64url.
var ErrBadMaster = errors.New("the MCP gateway master must be 32 bytes, base64url encoded")

// DecodeMaster reads a master as the control plane writes it.
func DecodeMaster(encoded string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(encoded), "="))
	if err != nil || len(b) != masterBytes {
		return nil, ErrBadMaster
	}
	return b, nil
}

// TenantKey is one tenant's key under master, the value its gateway holds as
// SUPATYPE_MCP_GATEWAY_KEY.
func TenantKey(master []byte, tenant string) string {
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte(tenant)) //nolint:errcheck
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Call is what one proof is bound to.
type Call struct {
	Method string
	// Target is the request target as sent: the escaped path and the query (URL.RequestURI).
	Target string
	// Tenant is the X-Supatype-Tenant header the call carries, empty when it carries none.
	Tenant string
	// Token is the bearer token the call carries.
	Token string
}

func (c Call) mac(key string, unix int64) string {
	tokenHash := sha256.Sum256([]byte(c.Token))
	msg := strings.Join([]string{
		version, c.Method, c.Target, c.Tenant, strconv.FormatInt(unix, 10), hex.EncodeToString(tokenHash[:]),
	}, "\n")
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(msg)) //nolint:errcheck
	return hex.EncodeToString(mac.Sum(nil))
}

// Sign returns the Header value for c under key at now.
func Sign(key string, c Call, now time.Time) string {
	unix := now.Unix()
	return "t=" + strconv.FormatInt(unix, 10) + ",s=" + c.mac(key, unix)
}

// Verify reports whether header is a fresh proof for c under key. An empty key verifies nothing.
func Verify(key, header string, c Call, now time.Time) bool {
	if strings.TrimSpace(key) == "" {
		return false
	}
	unix, sig, ok := parse(header)
	if !ok {
		return false
	}
	skew := now.Sub(time.Unix(unix, 0))
	if skew > MaxSkew || skew < -MaxSkew {
		return false
	}
	return hmac.Equal([]byte(c.mac(key, unix)), []byte(sig))
}

func parse(header string) (int64, string, bool) {
	ts, sig, ok := strings.Cut(strings.TrimSpace(header), ",")
	ts, okT := strings.CutPrefix(ts, "t=")
	sig, okS := strings.CutPrefix(sig, "s=")
	if !ok || !okT || !okS || sig == "" {
		return 0, "", false
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return unix, sig, true
}

type verifiedKey struct{}

// WithVerified records on ctx that the gateway checked a proof for token. Studio access reads it
// to admit that one token, and only while the request still carries it.
func WithVerified(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, verifiedKey{}, token)
}

// Verified reports whether ctx records a checked proof for exactly token.
func Verified(ctx context.Context, token string) bool {
	got, ok := ctx.Value(verifiedKey{}).(string)
	return ok && token != "" && got == token
}

// ClientIPHeader carries the address of the client that made the request, on a call from the MCP that
// has no bearer to identify it (the app MCP key exchange), so the gateway can limit by client. It is
// read only on a call whose proof is valid, which only the MCP can make.
const ClientIPHeader = "X-Supatype-Client-Ip"

// RelayClaim is the claim that marks a project user token the control plane minted to relay a call
// for a person (Phase-15.7 F1 (b)). Such a token has no project session of its own: the control plane
// checked the person's platform session. The gateway honours the marker only on an MCP route and
// only on a call whose proof checks under the tenant's key (WithRelayed), so a leaked marked token
// gets nothing on its own.
const RelayClaim = "mcp_relay"

type relayedKey struct{}

// WithRelayed records on ctx that the gateway admitted token as a call relayed by the control plane:
// the route is an MCP route and the proof verified under the tenant's key for exactly this call.
func WithRelayed(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, relayedKey{}, token)
}

// Relayed reports whether ctx records an admitted relayed call for exactly token.
func Relayed(ctx context.Context, token string) bool {
	got, ok := ctx.Value(relayedKey{}).(string)
	return ok && token != "" && got == token
}
