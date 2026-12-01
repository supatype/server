// Package redirecturi is the one rule for what an OAuth client may register as a redirect URI. The
// authorization server applies it to registered and dynamically registered clients and to the
// redirect URIs of a client metadata document alike, so a client cannot get a weaker rule by
// choosing how it is introduced.
package redirecturi

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// dangerousSchemes can lead to script execution or token leakage.
var dangerousSchemes = []string{"javascript", "data", "file", "vbscript", "about", "blob"}

// Validate reports why uri may not be a redirect URI. Schemes are compared case-insensitively, as
// RFC 3986 section 3.1 says they are. The checks follow:
//   - https://tools.ietf.org/html/rfc3986#section-4.3
//   - https://tools.ietf.org/html/rfc6819#section-5.1.1
func Validate(uri string) error {
	if uri == "" {
		return errors.New("redirect URI cannot be empty")
	}

	parsed, err := url.Parse(uri)
	if err != nil {
		return errors.New("invalid URL format")
	}

	if parsed.Scheme == "" || parsed.Host == "" {
		return errors.New("must have scheme and host")
	}

	for _, dangerous := range dangerousSchemes {
		if strings.EqualFold(parsed.Scheme, dangerous) {
			return fmt.Errorf("scheme '%s' is not allowed for security reasons", parsed.Scheme)
		}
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

	return nil
}
