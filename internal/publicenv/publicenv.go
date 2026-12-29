// Package publicenv serves a deployment's public frontend values: the address
// its API answers on and its anon key.
//
// The anon key is not a secret. It is the key every browser that loads the app
// already holds, and row-level security is what protects the data behind it.
// Serving it lets one frontend build run against any deployment that serves it,
// and lets `supatype build` fetch it for a self-hosted deployment. The service
// role key is never a field here, and an anon key that is really a service role
// token is refused, so no configuration can put one in a response.
package publicenv

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
)

const (
	// JSONPath is the document the CLI fetches.
	JSONPath = "/supatype-env.json"
	// ScriptPath is the same values as a script, for a static app's script tag.
	ScriptPath = "/supatype-env.js"

	// scriptGlobal is the name the generated client reads the values from.
	scriptGlobal = "window.__SUPATYPE_ENV__"

	missingAnonKey = "public env unavailable: SUPATYPE_ANON_KEY is not set on this server"
	serviceRoleKey = "public env refused: the configured SUPATYPE_ANON_KEY is a service role key, not an anon key"
	missingURL     = "public env unavailable: set SUPATYPE_URL or SUPATYPE_API_EXTERNAL_URL to this deployment's public API address"

	scriptType = "application/javascript; charset=utf-8"
)

// Values is what the two paths serve, and whether they serve it at all.
type Values struct {
	// Enabled is SUPATYPE_PUBLIC_ENV. Off, both paths are 404.
	Enabled bool `json:"-"`
	// URL is the public API address. Empty is a fault naming the settings, never
	// a guess from the request: the client has no other source for it.
	URL string `json:"url"`
	// AnonKey is SUPATYPE_ANON_KEY. Empty, or a service role token, is a fault.
	AnonKey string `json:"anonKey"`
	// Env is the site's own public values, name to value, which every visitor can read. Left out of
	// the document when empty, so a deployment with none serves what it always has.
	Env map[string]string `json:"env,omitempty"`
}

// PublicURL is the deployment's public API address: SUPATYPE_URL when it is
// set, else the auth service's API_EXTERNAL_URL, the same precedence the edge
// functions are given. The auth service accepts its external URL with or
// without its own /auth/v1 mount, so that suffix is removed to leave the root.
func PublicURL(supatypeURL, apiExternalURL string) string {
	for _, u := range []string{supatypeURL, apiExternalURL} {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			return strings.TrimSuffix(u, "/auth/v1")
		}
	}
	return ""
}

// Handler answers JSONPath and ScriptPath from v. The bodies and the verdict
// on the configuration are settled once: the values come from configuration
// and do not change while it runs.
//
// Switched off is 404 on both: the deployment chose not to publish.
// Misconfigured, the document is 503 naming the settings to fix, for the CLI
// and monitors. The script is 200 setting only that reason, because a browser
// runs no script whose answer is an error status and tells the page nothing
// about why it failed: the reason in the script is the only way the client can
// name the fault on its first call.
func Handler(v Values) http.Handler {
	return HandlerWith(v, nil, nil)
}

// rendered is both bodies for one address and one set of the site's public values.
type rendered struct {
	url    string
	values map[string]string
	doc    []byte
	script []byte
}

// render makes the JSON document and the script for v at url with the site's values env. json.Marshal
// escapes <, >, & and U+2028/U+2029, so the literal cannot close the script element or end the
// statement early. A struct of strings and a map of strings cannot fail to marshal.
func render(v Values, url string, env map[string]string) rendered {
	v.URL, v.Env = url, env
	doc, _ := json.Marshal(v)
	return rendered{url: url, values: maps.Clone(env), doc: doc, script: scriptOf(doc)}
}

// HandlerWith is Handler with the site's public values read from env on every request, so a change
// to them reaches the next page load with no restart. env may be nil, and may return nothing. A
// misconfigured deployment serves none of them: the fault is the whole answer. address, which may also
// be nil, is the project's own custom domain a request arrived on, or "": a page there is given that
// domain instead of v.URL. The bodies are made again only when the address or the values differ from the
// ones last made, not on every request.
func HandlerWith(v Values, env func(*http.Request) map[string]string, address func(*http.Request) string) http.Handler {
	v.URL = strings.TrimSpace(v.URL)
	v.AnonKey = strings.TrimSpace(v.AnonKey)
	problem := misconfiguration(v)
	fixed := render(v, v.URL, nil)
	if problem != "" {
		reason, _ := json.Marshal(struct {
			Error string `json:"error"`
		}{problem})
		fixed.script = scriptOf(reason)
	}
	var last atomic.Pointer[rendered]
	last.Store(&fixed)
	bodies := func(r *http.Request) *rendered {
		if problem != "" {
			return &fixed
		}
		url, values := v.URL, map[string]string(nil)
		if env != nil {
			values = env(r)
		}
		if address != nil {
			url = cmp.Or(address(r), url)
		}
		if cur := last.Load(); cur.url == url && maps.Equal(cur.values, values) {
			return cur
		}
		next := render(v, url, values)
		last.Store(&next)
		return &next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			w.Header().Set("Allow", "GET, HEAD")
			refuse(w, http.StatusMethodNotAllowed, "method not allowed")
		case !v.Enabled:
			refuse(w, http.StatusNotFound, "404 page not found")
		case r.URL.Path == ScriptPath:
			write(w, r, scriptType, cacheFor(problem), bodies(r).script)
		case problem != "":
			refuse(w, http.StatusServiceUnavailable, problem)
		default:
			write(w, r, "application/json; charset=utf-8", "no-cache", bodies(r).doc)
		}
	})
}

// scriptOf is the statement that hands literal to the client.
func scriptOf(literal []byte) []byte {
	return []byte(scriptGlobal + " = " + string(literal) + ";\n")
}

// cacheFor is the script's Cache-Control. no-cache rather than a max-age for
// values: they change when the deployment's configuration does, and a browser
// must revalidate rather than keep an old key. no-store for a reason, so
// neither a browser nor a CDN keeps a fault the next change may fix.
func cacheFor(problem string) string {
	if problem != "" {
		return "no-store"
	}
	return "no-cache"
}

// misconfiguration is everything that stops v being served, one problem per
// line with the key before the URL, or "" when nothing does. Every problem is
// named at once so a deployer fixes them in one pass rather than one per load.
// No answer echoes a value.
func misconfiguration(v Values) string {
	var problems []string
	switch {
	case v.AnonKey == "":
		problems = append(problems, missingAnonKey)
	case jwtRole(v.AnonKey) == "service_role":
		problems = append(problems, serviceRoleKey)
	}
	if v.URL == "" {
		problems = append(problems, missingURL)
	}
	return strings.Join(problems, "\n")
}

// jwtRole is the role claim of a JWT, or "" for a key that is not one. The
// signature is not checked: this only stops a key pasted into the wrong
// variable from being published, and a token that claims service_role is
// refused whoever signed it.
func jwtRole(key string) string {
	parts := strings.Split(key, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Role string `json:"role"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Role
}

// write sends body with status 200 and the headers both paths share.
func write(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", cacheControl)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// refuse answers with no-store, so neither a browser nor a CDN keeps a refusal
// that the next configuration change may lift.
func refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, status)
}
