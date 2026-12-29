package restcache

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/supatype/server/internal/authheader"
	"github.com/supatype/server/internal/jwtsecret"
)

type jwtClaims struct {
	Sub  string `json:"sub"`
	Role string `json:"role"`
	Exp  int64  `json:"exp"`

	// claims holds every top-level claim from a verified payload, with numbers
	// kept as json.Number so canonicalising them does not lose precision.
	claims map[string]any
}

// ParseClientPublic reads `public` from X-Supatype-Cache (e.g. max-age=60, public).
func ParseClientPublic(h http.Header) bool {
	raw := strings.TrimSpace(h.Get("X-Supatype-Cache"))
	if raw == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "public") {
			return true
		}
	}
	return false
}

// RestTableFromPath returns the first path segment for /table or /table/... (not /rpc).
func RestTableFromPath(path string) string {
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		return ""
	}
	seg := path
	if i := strings.IndexByte(path, '/'); i >= 0 {
		seg = path[:i]
	}
	seg = strings.TrimSpace(seg)
	if seg == "" || seg == "rpc" {
		return ""
	}
	return seg
}

// volatileTimeClaims are the standard JWT time claims that change on token
// refresh without changing what any access rule can observe. Every other claim,
// including app_metadata and other custom claims, is part of the cache identity.
var volatileTimeClaims = map[string]bool{"exp": true, "iat": true, "nbf": true}

// IdentityForCache returns the auth component of a cache key.
// usePublic gives the shared "global" scope. Otherwise it is role:sub plus a
// canonical fingerprint of the other verified claims when there are any, and
// an opaque hash for a token that cannot be verified or names no subject.
func IdentityForCache(req *http.Request, secrets jwtsecret.Set, usePublic bool) string {
	if usePublic {
		return "global"
	}
	token := bearerOrAPIKey(req)
	if token == "" {
		return "anon"
	}
	if claims := parseVerifiedJWT(token, secrets); claims != nil {
		role := strings.TrimSpace(claims.Role)
		if role == "" {
			role = "authenticated"
		}
		sub := strings.TrimSpace(claims.Sub)
		if sub != "" {
			fingerprint, ok := claimsFingerprint(claims.claims)
			if ok && fingerprint != "" {
				return role + ":" + sub + ":" + fingerprint
			}
			if ok {
				return role + ":" + sub
			}
		}
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// claimsFingerprint canonicalises every verified claim except the standard
// volatile time claims. It returns an empty fingerprint when the only claims
// are sub, role and those time claims, preserving the plain role:sub identity
// for tokens with no custom claims.
func claimsFingerprint(claims map[string]any) (string, bool) {
	custom := false
	filtered := make(map[string]any, len(claims))
	for name, value := range claims {
		if volatileTimeClaims[name] {
			continue
		}
		if name != "sub" && name != "role" {
			custom = true
		}
		filtered[name] = value
	}
	if !custom {
		return "", true
	}
	// json.Marshal sorts map keys and produces compact output, so two tokens
	// with the same claims in a different order or with different whitespace
	// produce the same fingerprint.
	canonical, err := json.Marshal(filtered)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:16]), true
}

func bearerOrAPIKey(req *http.Request) string {
	if token := authheader.Bearer(req.Header.Get("Authorization")); token != "" {
		return token
	}
	return strings.TrimSpace(req.Header.Get("apikey"))
}

// sharedScopeRoles are the token roles whose answers may fill a shared entry.
// Any other role may read past the rules that made the table shareable.
var sharedScopeRoles = map[string]bool{"": true, "anon": true, "authenticated": true}

// elevatedCaller reports whether the request presents such a role. The claims
// are read unverified on purpose: the answer can only narrow the cache scope.
func elevatedCaller(req *http.Request) bool {
	claims := parseJWTClaims(bearerOrAPIKey(req))
	return claims != nil && !sharedScopeRoles[claims.Role]
}

// parseVerifiedJWT returns the claims of a token whose signature is valid under
// one of the configured secrets. With no secret configured nothing verifies,
// so the caller falls back to hashing the token.
func parseVerifiedJWT(token string, secrets jwtsecret.Set) *jwtClaims {
	if secrets.Empty() {
		return nil
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil
	}
	if secrets.Try(func(secret string) error {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
		if hmac.Equal(mac.Sum(nil), sigBytes) {
			return nil
		}
		return errNotSigned
	}) != nil {
		return nil
	}
	return parseJWTClaims(token)
}

// parseJWTClaims reads the payload of a token that has already been verified.
func parseJWTClaims(token string) *jwtClaims {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	return decodeJWTClaims(payload)
}

func decodeJWTClaims(payload []byte) *jwtClaims {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var all map[string]any
	if err := dec.Decode(&all); err != nil {
		return nil
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil
	}

	var typed struct {
		Sub  string `json:"sub"`
		Role string `json:"role"`
		Exp  int64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &typed); err != nil {
		return nil
	}
	if typed.Exp > 0 && time.Now().Unix() > typed.Exp {
		return nil
	}
	if all == nil {
		all = map[string]any{}
	}
	return &jwtClaims{Sub: typed.Sub, Role: typed.Role, Exp: typed.Exp, claims: all}
}

var errNotSigned = errors.New("token is not signed with an accepted secret")
