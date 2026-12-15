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
// A tenant whose key was revoked has a key version n above 1 and the key is over tenant id, LF and n
// instead (TenantKeyVersion). A gateway that refuses a proof says which version it holds in
// X-Supatype-Key-Version (KeyVersionHeader).
//
// The control plane computes both (derived-hmac.ts), so a tenant gateway holds only its own key.
// On self-host the one key is a generated secret both containers read.
//
// The proof is an HMAC under the key over the method, the request target, the tenant, a timestamp, a
// random nonce, a hash of the bearer token and a hash of the request body, so it cannot be moved to
// another route, project, token or body, and it goes stale quickly. A verifier also refuses a second
// use of the same proof (ReplayCache).
//
// Wire format, v2 (the only one a signer sends):
//
//	X-Supatype-MCP-Proof: v=2,t=<unix seconds>,n=<32 hex>,s=<hex>
//	s = HMAC-SHA256(key, message), message = the lines below joined with LF
//	    supatype-mcp-proof-v2, METHOD, target, tenant, unix, nonce,
//	    hex(sha256(token)), hex(sha256(body))
//
// The empty body hashes the empty string. The legacy v1 header has no v and no n:
//
//	X-Supatype-MCP-Proof: t=<unix seconds>,s=<hex>
//
// and its message has no nonce and no body hash. The control plane carries the same code (mcp-proof.ts)
// and both sides check the vectors in the tests byte for byte.
package mcpproof

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// Header carries the proof on a call from the MCP to a project's gateway.
const Header = "X-Supatype-MCP-Proof"

// MaxSkew is how far a proof's timestamp may be from the gateway's clock, either way.
const MaxSkew = 60 * time.Second

// version is the domain separator of the v2 signed message, and versionV1 of the legacy one. Change
// them on both sides together.
const (
	version   = "supatype-mcp-proof-v2"
	versionV1 = "supatype-mcp-proof-v1"
)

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

// KeyVersionHeader is the response header a gateway adds when it refuses a call whose MCP proof does not
// verify: the tenant key version it holds. The caller can derive the key for that version and try once more.
const KeyVersionHeader = "X-Supatype-Key-Version"

// TenantKeyVersion is one tenant's key at a key version. Version 1 (and anything below, which is not a
// version) is TenantKey exactly; version n above 1 derives over the tenant id, a newline and n, so bumping
// the version cancels the old key of one tenant without touching any other.
func TenantKeyVersion(master []byte, tenant string, version int) string {
	if version <= 1 {
		return TenantKey(master, tenant)
	}
	return TenantKey(master, tenant+"\n"+strconv.Itoa(version))
}

// ParseKeyVersion reads a key version from a header or setting value: digits only, no sign, no leading
// zero, at least 1 and within int32 so it is the same number everywhere it is read.
func ParseKeyVersion(raw string) (int, bool) {
	if raw == "" || raw[0] == '0' || len(raw) > 10 {
		return 0, false
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 || n > math.MaxInt32 {
		return 0, false
	}
	return int(n), true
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
	// Body is exactly the bytes sent as the request body, empty when there is none.
	Body []byte
}

// proof is a parsed Header value. v2 is false for the legacy form, which has no nonce.
type proof struct {
	v2    bool
	unix  int64
	nonce string
	sig   string
}

func hmacHex(key string, parts []string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(strings.Join(parts, "\n"))) //nolint:errcheck
	return hex.EncodeToString(mac.Sum(nil))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// mac is the signature for p under key: v2 covers the nonce and the body, v1 neither.
func (c Call) mac(key string, p proof) string {
	unix := strconv.FormatInt(p.unix, 10)
	tokenHash := sha256Hex([]byte(c.Token))
	if !p.v2 {
		return hmacHex(key, []string{versionV1, c.Method, c.Target, c.Tenant, unix, tokenHash})
	}
	return hmacHex(key, []string{version, c.Method, c.Target, c.Tenant, unix, p.nonce, tokenHash, sha256Hex(c.Body)})
}

// NewNonce returns a fresh 16 byte random nonce as 32 hex characters, so two proofs for the same call
// in the same second still differ.
func NewNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("mcpproof: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// Sign returns the v2 Header value for c under key at now, with a fresh nonce.
func Sign(key string, c Call, now time.Time) string {
	return SignWithNonce(key, c, now, NewNonce())
}

// SignWithNonce is Sign with the nonce given, for the shared test vectors.
func SignWithNonce(key string, c Call, now time.Time, nonce string) string {
	p := proof{v2: true, unix: now.Unix(), nonce: nonce}
	return "v=2,t=" + strconv.FormatInt(p.unix, 10) + ",n=" + nonce + ",s=" + c.mac(key, p)
}

// Verify reports whether header is a fresh proof for c under key. An empty key verifies nothing. It
// does not refuse a replay: see VerifyOnce.
//
// ROLLOUT: a legacy v1 proof does not cover the body, so it is accepted only for a call with an empty
// body. That keeps pods still on the old image working for GETs during the deploy. Remove the v1
// branch (parse's legacy form and the Body check below) once the MCP and the control plane are both
// deployed with v2 signing.
func Verify(key, header string, c Call, now time.Time) bool {
	_, ok := verify(key, header, c, now)
	return ok
}

func verify(key, header string, c Call, now time.Time) (proof, bool) {
	if strings.TrimSpace(key) == "" {
		return proof{}, false
	}
	p, ok := parse(header)
	if !ok || (!p.v2 && len(c.Body) > 0) {
		return proof{}, false
	}
	skew := now.Sub(time.Unix(p.unix, 0))
	if skew > MaxSkew || skew < -MaxSkew {
		return proof{}, false
	}
	return p, hmac.Equal([]byte(c.mac(key, p)), []byte(p.sig))
}

// VerifyOnce is Verify plus the replay check: a second use of the same v2 proof is refused while it
// could still verify. A nil cache checks no replay. A v1 proof is not cached, because it has no nonce
// and two identical calls in one second sign identically; it is only accepted for an empty body and
// goes with v1 (see Verify).
func VerifyOnce(cache *ReplayCache, key, header string, c Call, now time.Time) bool {
	p, ok := verify(key, header, c, now)
	if !ok {
		return false
	}
	if cache == nil || !p.v2 {
		return true
	}
	return cache.Admit(p.sig, time.Unix(p.unix, 0).Add(MaxSkew), now)
}

// parse reads either header form: "t=<unix>,s=<hex>" (v1) or "v=2,t=<unix>,n=<hex>,s=<hex>" (v2).
func parse(header string) (proof, bool) {
	fields := strings.Split(strings.TrimSpace(header), ",")
	p := proof{}
	switch len(fields) {
	case 2:
	case 4:
		v, ok := strings.CutPrefix(fields[0], "v=")
		n, okN := strings.CutPrefix(fields[2], "n=")
		if !ok || v != "2" || !okN || n == "" {
			return proof{}, false
		}
		p.v2, p.nonce, fields = true, n, []string{fields[1], fields[3]}
	default:
		return proof{}, false
	}
	ts, okT := strings.CutPrefix(fields[0], "t=")
	sig, okS := strings.CutPrefix(fields[1], "s=")
	unix, err := strconv.ParseInt(ts, 10, 64)
	if !okT || !okS || sig == "" || err != nil {
		return proof{}, false
	}
	p.unix, p.sig = unix, sig
	return p, true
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

// ModeClaim is the claim that binds a relayed token to the acting mode the control plane resolved for the
// call, "studio" or "elevated". The gateway refuses a relayed call whose X-Supatype-Acting-Mode header is not
// that mode, so a token made for one mode cannot be replayed in another.
const ModeClaim = "mcp_mode"

// RoleClaim carries the project Studio role the control plane resolved for an elevated call made for a
// person with no linked project user (admin or developer), which the gateway cannot look up for them.
const RoleClaim = "mcp_role"

// ElevatedRelayRole is the role of that token. No upstream (PostgREST, storage, the SQL runner, the auth
// admin API) knows it, so the token is no credential anywhere but on a proven relayed call.
const ElevatedRelayRole = "supatype_mcp_elevated"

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
