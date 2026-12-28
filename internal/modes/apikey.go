package modes

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/jwtsecret"
)

// Data-plane prefixes that require a project API key. Every route the gateway
// marks DataPlane must be here (TestEveryGatewayRouteIsGatedOrExempt). `/auth/v1` is deliberately
// absent: the auth service enforces its own credentials there, and the control plane
// proxies admin calls through it.
var apiKeyProtectedPrefixes = []string{
	"/rest/v1",
	"/graphql/v1",
	"/nested/v1",
	"/storage/v1",
	"/realtime/v1",
	"/functions/v1",
}

// apiKeyRequired reports whether this request must carry a project API key.
//
// The exemptions are not conveniences: each one is a caller that physically
// cannot send a header:
//   - CORS preflight (OPTIONS) carries no custom headers, so gating it breaks
//     every browser request;
//   - public storage objects are fetched by <img src> and plain links (isPublicRead);
//   - so are signed URLs, whose token the storage service judges (isSignedRead).
func apiKeyRequired(r *http.Request) bool {
	if r.Method == http.MethodOptions {
		return false
	}
	if isPublicRead(r) || isSignedRead(r) {
		return false
	}
	path := r.URL.Path
	for _, prefix := range apiKeyProtectedPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

// isPublicRead reports whether r reads one object of a public bucket: a GET or HEAD of
// /storage/v1/object/public/<bucket>/<path>. The one leading "/" a client may write before a name,
// which the storage service strips, is allowed for.
func isPublicRead(r *http.Request) bool {
	segments := readSegments(r, "/storage/v1/object/public/")
	if len(segments) > 2 && segments[1] == "" {
		segments = slices.Delete(segments, 1, 2)
	}
	return isObjectPath(segments)
}

// isSignedRead reports whether r reads one object through a signed URL: a GET or HEAD of
// /storage/v1/object/sign/<bucket>/<path> carrying one token. The storage service serves only what
// the token names.
func isSignedRead(r *http.Request) bool {
	if !isObjectPath(readSegments(r, "/storage/v1/object/sign/")) {
		return false
	}
	tokens := r.URL.Query()["token"]
	return len(tokens) == 1 && tokens[0] != ""
}

// readSegments is what follows prefix in the path of a GET or HEAD, split into segments, or nil for
// any other request. The storage service routes on the path as written, so it is judged as written.
func readSegments(r *http.Request, prefix string) []string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	if !ok {
		return nil
	}
	return strings.Split(rest, "/")
}

// isObjectPath reports whether segments are plainly a bucket and the name of an object in it.
func isObjectPath(segments []string) bool {
	return len(segments) >= 2 && !slices.ContainsFunc(segments, isStepSegment)
}

// isStepSegment reports whether an escaped path segment is path structure rather than a name, once
// decoded: empty, "." or "..", or holding a "/". A backslash is a character of a name, so it is
// refused only where reading it as a separator would make such a step.
func isStepSegment(segment string) bool {
	name, err := url.PathUnescape(segment)
	if err != nil || strings.Contains(name, "/") {
		return true
	}
	return slices.ContainsFunc(strings.Split(name, `\`), func(part string) bool {
		return part == "" || part == "." || part == ".."
	})
}

// extractAPIKey reads the key from the header, the bearer token, or the query
// string. The query string is required because a browser cannot set headers on
// a WebSocket upgrade, which is how Realtime connects.
func extractAPIKey(r *http.Request) string {
	if key := strings.TrimSpace(r.Header.Get("apikey")); key != "" {
		return key
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
			if token := strings.TrimSpace(auth[7:]); token != "" {
				return token
			}
		}
	}
	if key := strings.TrimSpace(r.URL.Query().Get("apikey")); key != "" {
		return key
	}
	// @supatype/client opens `/realtime/v1?token=<jwt>`. Accepted on the realtime
	// path only, so no other route reads a credential from a URL it never used.
	if isRealtimePath(r.URL.Path) {
		return strings.TrimSpace(r.URL.Query().Get("token"))
	}
	return ""
}

func isRealtimePath(path string) bool {
	return path == "/realtime/v1" || strings.HasPrefix(path, "/realtime/v1/")
}

// APIKeyRoleFromToken verifies a key against the project's JWT secret and
// returns its role. An unverifiable key, or one whose role is not a PostgREST
// role, yields "".
func APIKeyRoleFromToken(token string, secrets jwtsecret.Set) string {
	if token == "" || secrets.Empty() {
		return ""
	}
	claims := jwt.MapClaims{}
	err := secrets.Try(func(secret string) error {
		claims = jwt.MapClaims{}
		_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
			if t.Method != jwt.SigningMethodHS256 {
				return nil, jwt.ErrSignatureInvalid
			}
			return []byte(secret), nil
		})
		return err
	})
	if err != nil {
		return ""
	}

	// The top-level `role` claim is the PostgREST role. Application roles live in
	// app_metadata and are irrelevant here; this gate only proves the caller
	// holds a key issued for this project.
	role, _ := claims["role"].(string)
	switch role {
	case "anon", "authenticated", "service_role":
		return role
	default:
		return ""
	}
}

// APIKeyMiddleware rejects data-plane requests that do not carry a valid project
// API key. Without it, an unkeyed request reaches PostgREST and is executed as
// the anon role, leaving the whole API surface reachable by anyone who knows the
// project ref, unattributable and impossible to rate limit or revoke.
func APIKeyMiddleware(secrets jwtsecret.Set, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !apiKeyRequired(r) {
			next.ServeHTTP(w, r)
			return
		}

		// Fail closed on misconfiguration rather than waving traffic through.
		if secrets.Empty() {
			writeJSONError(w, http.StatusInternalServerError, "misconfigured",
				"API key verification is not configured on this gateway")
			return
		}

		key := extractAPIKey(r)
		if key == "" {
			writeJSONError(w, http.StatusUnauthorized, "no_api_key",
				"No API key found in request. Pass the project anon key as the `apikey` header.")
			return
		}
		if APIKeyRoleFromToken(key, secrets) == "" {
			writeJSONError(w, http.StatusUnauthorized, "invalid_api_key",
				"Invalid API key for this project.")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// writeJSONError mirrors the shape Kong and the control plane return, so clients
// can handle gateway errors uniformly.
func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}
