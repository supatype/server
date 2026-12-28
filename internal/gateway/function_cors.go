package gateway

// Per-function CORS. The project's list decides for every path, except under
// /functions/v1/<name> for a function whose manifest entry (function_cors) says otherwise.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/supatype/server/internal/corsorigins"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/proxy"
)

// functionCORS is one function's override.
type functionCORS struct {
	// self hands CORS to the function's own code.
	self bool
	// origins replaces the project's list, in canonical form. Empty allows no browser origin.
	origins []string
}

// parseFunctionCORS reads one function_cors value. ok is false for anything but the two shapes,
// "self" and {"origins": [...]}: the project's list is the answer then, never something wider.
func parseFunctionCORS(raw json.RawMessage) (functionCORS, bool) {
	var word string
	if json.Unmarshal(raw, &word) == nil {
		return functionCORS{self: word == "self"}, word == "self"
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || len(object) != 1 {
		return functionCORS{}, false
	}
	var origins []string
	if json.Unmarshal(object["origins"], &origins) != nil || origins == nil {
		return functionCORS{}, false
	}
	normalised, err := corsorigins.Normalise(origins)
	if err != nil {
		return functionCORS{}, false
	}
	return functionCORS{origins: normalised}, true
}

// functionNamePattern is the name rule the CLI and control planes hold a function to. It admits no
// "%", so a segment matching it reads the same escaped (as the worker gets it) and decoded (as this
// server routes it).
var functionNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// corsFunctionName is the function a request for u runs, or false when u is not plainly a call to
// one. It is stricter than routing on purpose: a path the gateway and the worker could read
// differently (an encoded slash or letter, a dot segment, a doubled /functions/v1) takes no
// function's override and follows the project's list.
func corsFunctionName(u *url.URL) (string, bool) {
	rest, ok := strings.CutPrefix(u.EscapedPath(), "/functions/v1/")
	if !ok || hasDotSegment(u) || reservedFunctionRoute(rest) {
		return "", false
	}
	name, after, _ := strings.Cut(strings.TrimLeft(rest, "/"), "/")
	// The worker drops one leading /functions/v1 from what it is sent, so this runs another name.
	if name == "functions" && (after == "v1" || strings.HasPrefix(after, "v1/")) {
		return "", false
	}
	return name, functionNamePattern.MatchString(name)
}

func functionCORSRule(manifestFor func(*http.Request) *proxy.RouteManifest, req *http.Request) (functionCORS, bool) {
	name, ok := corsFunctionName(req.URL)
	if !ok || manifestFor == nil {
		return functionCORS{}, false
	}
	m := manifestFor(req)
	if m == nil {
		return functionCORS{}, false
	}
	return parseFunctionCORS(m.FunctionCORS[name])
}

// withFunctionCORS is project, the deployment's own CORS layer, with each function's override in
// its place on that function's path.
func withFunctionCORS(manifestFor func(*http.Request) *proxy.RouteManifest, project Middleware) Middleware {
	return func(next http.Handler) http.Handler {
		fallback := project(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			rule, ok := functionCORSRule(manifestFor, req)
			switch {
			case !ok:
				fallback.ServeHTTP(w, req)
			case rule.self:
				// Preflight and response headers are the function's, so no CORS layer runs.
				next.ServeHTTP(w, req.WithContext(proxy.WithUpstreamCORS(req.Context())))
			default:
				origins := func(*http.Request) []string { return rule.origins }
				modes.AllowlistCORSMiddleware(origins, next).ServeHTTP(w, req)
			}
		})
	}
}
