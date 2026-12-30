package utilities

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/redirecturi"
	"github.com/supatype/server/internal/stff"
)

func getIPAddressWithXFF(r *http.Request) string {
	if r.Header != nil {
		xForwardedFor := r.Header.Get("X-Forwarded-For")
		if xForwardedFor != "" {
			ips := strings.Split(xForwardedFor, ",")
			for i := range ips {
				ips[i] = strings.TrimSpace(ips[i])
			}

			for _, ip := range ips {
				if ip != "" {
					parsed := net.ParseIP(ip)
					if parsed == nil {
						continue
					}

					return parsed.String()
				}
			}
		}
	}

	return RemoteHost(r)
}

// RemoteHost is the connection's remote address without its port. Every new connection has a new
// source port, so a limit keyed on host:port would give each connection a fresh allowance.
func RemoteHost(r *http.Request) string {
	return stff.RemoteHost(r.RemoteAddr)
}

// GetIPAddress returns the real IP address of the HTTP request.
func GetIPAddress(r *http.Request) string {
	if addr, ok := stff.DecidedAddress(r); ok {
		return addr
	}

	if stffAddr, ok := stff.GetIPAddress(r); ok {
		return stffAddr
	}

	return getIPAddressWithXFF(r)
}

// GetBodyBytes reads the whole request body properly into a byte array.
func GetBodyBytes(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}

	originalBody := req.Body
	defer SafeClose(originalBody)

	buf, err := io.ReadAll(originalBody)
	if err != nil {
		return nil, err
	}

	req.Body = io.NopCloser(bytes.NewReader(buf))

	return buf, nil
}

// GrantType is the grant a token request asks for. It is read from the query string and nowhere
// else, so the gateway that counts and holds sign-ins, the captcha check and the token handler all
// see the same value; reading the body as a form would let the three disagree.
func GrantType(r *http.Request) string {
	return r.URL.Query().Get("grant_type")
}

func GetReferrer(r *http.Request, config *conf.GlobalConfiguration) string {
	// try get redirect url from query or post data first
	reqref := getRedirectTo(r)
	if IsRedirectURLValid(config, reqref) {
		return reqref
	}

	// instead try referrer header value
	reqref = r.Referer()
	if IsRedirectURLValid(config, reqref) {
		return reqref
	}

	return config.SiteURL
}

var decimalIPAddressPattern = regexp.MustCompile("^[0-9]+$")

// numericHostPattern matches a host a browser reads as an IPv4 address: its last label is a decimal or
// hexadecimal number (WHATWG URL, "ends in a number"). No domain name ends that way.
var numericHostPattern = regexp.MustCompile(`(?i)(^|\.)([0-9]+|0x[0-9a-f]*)$`)
var regularHostname = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$")

func IsRedirectURLValid(config *conf.GlobalConfiguration, redirectURL string) bool {
	if redirectURL == "" {
		return false
	}

	base, berr := url.Parse(config.SiteURL)
	refurl, rerr := url.Parse(redirectURL)

	// A script or local-content scheme is refused whatever its host or the allow list says
	if rerr == nil && redirecturi.IsDangerousScheme(refurl.Scheme) {
		return false
	}

	// As long as the referrer came from the site, we will redirect back there
	if berr == nil && rerr == nil && isSameSite(base, refurl) {
		return true
	}

	if rerr != nil {
		// redirect URL is for some reason invalid
		return false
	}

	scheme := strings.TrimSuffix(strings.ToLower(refurl.Scheme), ":")
	isHTTP := scheme == "http" || scheme == "https"

	if decimalIPAddressPattern.MatchString(refurl.Hostname()) {
		// IP address in decimal form also not allowed in redirects!
		return false
	} else if ip := net.ParseIP(refurl.Hostname()); ip != nil {
		return ip.IsLoopback()
	} else if isHTTP && !isPlainWebHost(refurl) {
		return false
	}

	// The configured authorization pages (the consent page) are where a sign-in started there returns to
	if isAuthorizationPageURL(config, refurl) {
		return true
	}

	// For case when user came from mobile app or other permitted resource - redirect back
	for _, pattern := range config.URIAllowListMap {
		// only match without the fragment
		matchAgainst, _, _ := strings.Cut(redirectURL, "#")

		if pattern.Match(matchAgainst) {
			return true
		}
	}

	return false
}

// isSameSite reports whether refurl is on the site's host. A site address with no host, such as a
// native app's bare scheme, is matched by its scheme instead.
func isSameSite(site, refurl *url.URL) bool {
	if site.Hostname() == "" {
		return refurl.Hostname() == "" && site.Scheme != "" && site.Scheme == refurl.Scheme
	}
	return site.Hostname() == refurl.Hostname()
}

// isPlainWebHost reports whether an http(s) address names its host plainly: ordinary hostname
// characters, no user name in front, and not a number a browser would read as an IP address.
func isPlainWebHost(refurl *url.URL) bool {
	host := refurl.Hostname()
	return refurl.User == nil && regularHostname.MatchString(host) && !numericHostPattern.MatchString(host)
}

// getRedirectTo tries extract redirect url from header or from query params
func getRedirectTo(r *http.Request) (reqref string) {
	reqref = r.Header.Get("redirect_to")
	if reqref != "" {
		return
	}

	if err := r.ParseForm(); err == nil {
		reqref = r.Form.Get("redirect_to")
	}

	return
}

// RoutePath is the path chi routes a request on below the mount that routed it, the remainder the
// mount left in the route context. With no such remainder it is fallback, which the caller picks
// for where it sits: the mount's own root for a handler under one mount, the request's whole path
// for a check that judges a path anywhere on the router.
func RoutePath(r *http.Request, fallback string) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil && rctx.RoutePath != "" {
		return rctx.RoutePath
	}
	return fallback
}

// isAuthorizationPageURL reports whether refurl is one of the configured authorization pages: the
// AuthorizationPath fallback or an absolute entry of AuthorizationPages. The scheme, host and port
// must match exactly and the path must be the page's path (normalised) or sit beneath it. A page
// given as a relative path lives on the site, which is already a valid return address.
func isAuthorizationPageURL(config *conf.GlobalConfiguration, refurl *url.URL) bool {
	if refurl.User != nil || refurl.Host == "" {
		return false
	}
	pages := []string{config.OAuthServer.AuthorizationPath}
	for _, page := range config.OAuthServer.AuthorizationPages {
		pages = append(pages, page)
	}
	for _, raw := range pages {
		page, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || page.Host == "" || (page.Scheme != "http" && page.Scheme != "https") {
			continue
		}
		if !strings.EqualFold(page.Scheme, refurl.Scheme) || !strings.EqualFold(page.Host, refurl.Host) {
			continue
		}
		pagePath := path.Clean("/" + page.Path)
		refPath := path.Clean("/" + refurl.Path)
		if refPath == pagePath || strings.HasPrefix(refPath, strings.TrimSuffix(pagePath, "/")+"/") {
			return true
		}
	}
	return false
}
