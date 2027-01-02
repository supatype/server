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

	// An address that cannot be read, and a script or local-content scheme, are refused whatever
	// the host or the allow list says
	refurl, err := url.Parse(redirectURL)
	if err != nil || redirecturi.IsDangerousScheme(refurl.Scheme) {
		return false
	}

	// The site's own addresses, and this machine's by IP address, need no allow list entry
	site, siteErr := url.Parse(config.SiteURL)
	if siteErr == nil && isSameSite(site, refurl) {
		return true
	}
	if ip := net.ParseIP(refurl.Hostname()); ip != nil && ip.IsLoopback() {
		return true
	}

	// The site's host is the operator's own, so another port or scheme of it may be listed whatever
	// it looks like. Any other host must be one the allow list may name.
	onSiteHost := siteErr == nil && refurl.User == nil && site.Hostname() != "" && site.Hostname() == refurl.Hostname()
	if !onSiteHost && !isListableHost(refurl) {
		return false
	}

	// The configured authorization pages (the consent page) are where a sign-in started there returns to
	return isAuthorizationPageURL(config, refurl) || isOnAllowList(config, redirectURL)
}

// isListableHost reports whether the allow list may name refurl's host: not an IP address, in any
// form, and for http(s) a plainly written name.
func isListableHost(refurl *url.URL) bool {
	if decimalIPAddressPattern.MatchString(refurl.Hostname()) || net.ParseIP(refurl.Hostname()) != nil {
		return false
	}
	return !isWebScheme(refurl.Scheme) || isPlainWebHost(refurl)
}

// isOnAllowList matches an address, without its fragment, against the configured patterns, such as a
// mobile app's or another permitted resource's.
func isOnAllowList(config *conf.GlobalConfiguration, redirectURL string) bool {
	matchAgainst, _, _ := strings.Cut(redirectURL, "#")
	for _, pattern := range config.URIAllowListMap {
		if pattern.Match(matchAgainst) {
			return true
		}
	}
	return false
}

// isSameSite reports whether refurl has the site's origin: scheme, host and port. A loopback host
// keeps every port, over http or https, as development servers and native apps pick their own. A
// site address with no host, such as a native app's bare scheme, is matched by its scheme.
func isSameSite(site, refurl *url.URL) bool {
	if site.Hostname() == "" {
		return refurl.Hostname() == "" && site.Scheme != "" && site.Scheme == refurl.Scheme
	}
	if site.Hostname() != refurl.Hostname() {
		return false
	}
	sameScheme := site.Scheme == refurl.Scheme
	if isLoopbackHost(refurl.Hostname()) {
		return sameScheme || isWebScheme(refurl.Scheme)
	}
	return sameScheme && effectivePort(site) == effectivePort(refurl)
}

// isLoopbackHost reports whether host names this machine.
func isLoopbackHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	name := strings.ToLower(host)
	return name == "localhost" || strings.HasSuffix(name, ".localhost")
}

func isWebScheme(scheme string) bool {
	return scheme == "http" || scheme == "https"
}

// effectivePort is the port an address is reached on, written out or not.
func effectivePort(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case u.Scheme == "http":
		return "80"
	case u.Scheme == "https":
		return "443"
	}
	return ""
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
