// Package redirecturi holds the rules for what an OAuth client may register as a redirect URI. Validate
// is the general rule; ValidateSelfRegistered is the stricter one the authorization server applies to
// dynamically registered clients and to the redirect URIs of a client metadata document, so a client
// that introduces itself cannot claim a private-use scheme.
package redirecturi

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// dangerousSchemes can lead to script execution or token leakage.
var dangerousSchemes = []string{"javascript", "data", "file", "vbscript", "about", "blob"}

// Validate reports why uri may not be a redirect URI. Schemes are compared case-insensitively, as
// RFC 3986 section 3.1 says they are. The checks follow:
//   - https://tools.ietf.org/html/rfc3986#section-4.3
//   - https://tools.ietf.org/html/rfc6819#section-5.1.1
func Validate(uri string) error {
	parsed, err := parse(uri)
	if err != nil {
		return err
	}
	return validateParsed(uri, parsed)
}

// IsDangerousScheme reports whether a URL of this scheme can run script or read local content, so it
// is never a place to send someone.
func IsDangerousScheme(scheme string) bool {
	return slices.ContainsFunc(dangerousSchemes, func(dangerous string) bool {
		return strings.EqualFold(scheme, dangerous)
	})
}

// isSeparator reports a character a redirect URI may not hold: a client's list is stored comma
// separated, and whitespace and control characters have no place in an address.
func isSeparator(r rune) bool {
	return r == ',' || unicode.IsSpace(r) || unicode.IsControl(r)
}

// parse is the one place a redirect URI is parsed, so each rule parses it exactly once.
func parse(uri string) (*url.URL, error) {
	if uri == "" {
		return nil, errors.New("redirect URI cannot be empty")
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		return nil, errors.New("invalid URL format")
	}
	return parsed, nil
}

// validateParsed is the general rule applied to a URI that has already been parsed.
func validateParsed(uri string, parsed *url.URL) error {
	if parsed.Scheme == "" || parsed.Host == "" {
		return errors.New("must have scheme and host")
	}

	if IsDangerousScheme(parsed.Scheme) {
		return fmt.Errorf("scheme '%s' is not allowed for security reasons", parsed.Scheme)
	}

	// HTTP is only allowed for loopback; https and custom schemes (myapp://) are allowed.
	if strings.EqualFold(parsed.Scheme, "http") {
		host := parsed.Hostname()
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			return errors.New("HTTP scheme only allowed for localhost")
		}
	}

	if parsed.Fragment != "" {
		return errors.New("fragment not allowed in redirect URI")
	}

	if strings.IndexFunc(uri, isSeparator) >= 0 {
		return errors.New("must not contain a comma, whitespace or control character")
	}

	return nil
}

// ValidateSelfRegistered is Validate for a client that introduced itself, by dynamic registration or a
// client metadata document, rather than being registered by an administrator. Anyone can make such a
// client, so a private-use scheme (myapp://) that another app on the device could claim is refused:
// the redirect must be https, or http on a loopback host (which Validate already limits http to).
func ValidateSelfRegistered(uri string) error {
	parsed, err := parse(uri)
	if err != nil {
		return err
	}
	if err := validateParsed(uri, parsed); err != nil {
		return err
	}
	if !strings.EqualFold(parsed.Scheme, "https") && !strings.EqualFold(parsed.Scheme, "http") {
		return fmt.Errorf("scheme '%s' is not allowed: use https, or http on a loopback host", parsed.Scheme)
	}
	return nil
}

// Matches reports whether requested is an acceptable redirect for a registered URI. An exact string
// match passes. For loopback URIs, RFC 8252 section 7.3 allows a native client to use any port at
// request time, so the port is ignored when scheme, host, path and query are unchanged.
func Matches(registered, requested string) bool {
	if registered == requested {
		return true
	}
	reg, err := url.Parse(registered)
	if err != nil || !isLoopback(reg) {
		return false
	}
	req, err := url.Parse(requested)
	if err != nil || !isLoopback(req) {
		return false
	}
	return reg.User == nil && req.User == nil &&
		strings.EqualFold(reg.Scheme, req.Scheme) &&
		strings.EqualFold(reg.Hostname(), req.Hostname()) &&
		reg.EscapedPath() == req.EscapedPath() &&
		reg.RawQuery == req.RawQuery && reg.Fragment == req.Fragment
}

func isLoopback(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
