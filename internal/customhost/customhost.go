// Package customhost tells which of a project's verified custom domains a request arrived on, so
// what the project says about its own address names the domain the caller used.
package customhost

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/supatype/server/internal/origins"
)

// IsAppResource reports whether s is the app MCP resource of some host, as the platform lists it once for
// every verified custom domain in the allowed OAuth resources: path /mcp/v1 over https, or over http on
// this machine alone.
func IsAppResource(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/mcp/v1" {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname()))
}

// Origins is the normalised, distinct origins of the app MCP resources in resources, without the
// origin of platformURL: the project's verified custom domains.
func Origins(resources []string, platformURL string) []string {
	out := []string{}
	platform, _ := origins.Origin(platformURL)
	seen := map[string]struct{}{platform: {}}
	for _, raw := range resources {
		resource, ok := origins.Resource(raw)
		if !ok || !IsAppResource(resource) {
			continue
		}
		origin, _ := origins.Origin(resource)
		if _, dup := seen[origin]; dup {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out
}

// Origin is the entry of allowed (as Origins returns them) that r arrived on, or "" when it arrived on
// any other host. The host is the gateway's X-Forwarded-Host, else the request's own. It only ever
// picks from the list, so a forged header can name nothing but another of the project's own domains.
func Origin(r *http.Request, allowed []string) string {
	host, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Host"), ",")
	if host = strings.TrimSpace(host); host == "" {
		host = r.Host
	}
	for _, origin := range allowed {
		scheme, _, _ := strings.Cut(origin, "://")
		if got, ok := origins.Origin(scheme + "://" + host); ok && got == origin {
			return origin
		}
	}
	return ""
}

// Issuer is the address of the project's auth server on origin.
func Issuer(origin string) string { return origin + "/auth/v1" }
