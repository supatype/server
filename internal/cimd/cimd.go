// Package cimd resolves OAuth Client ID Metadata Documents
// (draft-ietf-oauth-client-id-metadata-document): a client_id that is an https URL whose content is
// the client's metadata. The package has no database or configuration dependency so its rules can
// be tested on their own.
package cimd

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Limits from the app MCP contract, section 8.6.
const (
	MaxDocumentBytes = 5 * 1024
	FetchTimeout     = 5 * time.Second
	MinCacheTTL      = 5 * time.Minute
	MaxCacheTTL      = 24 * time.Hour
	MaxNameRunes     = 200
	maxURLLength     = 2048
)

// Error is a failure to resolve a client_id URL. Transient failures (network, 5xx) say nothing about
// the client itself, so a caller can answer them differently from a document that is wrong.
type Error struct {
	Message   string
	Transient bool
}

func (e *Error) Error() string { return e.Message }

func invalid(msg string) *Error   { return &Error{Message: msg} }
func transient(msg string) *Error { return &Error{Message: msg, Transient: true} }

// IsClientIDURL reports whether a client_id is shaped like a URL rather than a registered UUID.
func IsClientIDURL(s string) bool { return strings.Contains(s, "://") }

// ValidateURL checks a client_id URL against the draft's section 3 rules. The string is compared as
// it was sent: nothing is normalized, so the scheme must already be lower case.
func ValidateURL(raw string) (*url.URL, error) { return validateURL(raw, false) }

// validateURL is ValidateURL, with anyPort letting a test reach a server on a port other than 443.
func validateURL(raw string, anyPort bool) (*url.URL, error) {
	if len(raw) > maxURLLength {
		return nil, errors.New("client_id URL is too long")
	}
	if !strings.HasPrefix(raw, "https://") {
		return nil, errors.New("client_id URL must use the https scheme")
	}
	if strings.ContainsAny(raw, `\#`) {
		return nil, errors.New("client_id URL must not contain a fragment or a backslash")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("client_id is not a valid URL")
	}
	if u.User != nil {
		return nil, errors.New("client_id URL must not contain credentials")
	}
	if u.Hostname() == "" {
		return nil, errors.New("client_id URL must have a host")
	}
	if !isASCII(u.Hostname()) {
		return nil, errors.New("client_id URL host must be ASCII: write an internationalized host in its xn-- form")
	}
	if port := u.Port(); !anyPort && port != "" && port != "443" {
		return nil, errors.New("client_id URL must use port 443")
	}
	if u.Path == "" || u.Path == "/" {
		return nil, errors.New("client_id URL must have a path other than /")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return nil, errors.New("client_id URL must not contain dot segments")
		}
	}
	return u, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// deniedPrefixes are the ranges a metadata fetch must never reach: loopback, private, link-local,
// unique-local, and the other special-use blocks that are not globally routable. ::/96 (IPv4-compatible) and
// ::ffff:0:0/96 (IPv4-mapped) and ::ffff:0:0:0/96 (SIIT, IPv4-translated) carry an IPv4 address that PublicIP judges as IPv4, and are denied outright
// as well, as are the NAT64 (64:ff9b::/96, 64:ff9b:1::/48), 6to4 (2002::/16) and Teredo (2001::/23)
// forms.
var deniedPrefixes = parsePrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	"::/96", "::/128", "::1/128", "::ffff:0:0/96", "::ffff:0:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
	"2002::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
)

func parsePrefixes(in ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(in))
	for i, p := range in {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// PublicIP reports whether addr is a globally routable unicast address. An IPv4 address carried in an
// IPv6 one is judged as the IPv4 address.
func PublicIP(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	for _, p := range deniedPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// RowIsFor reports whether a client row is the metadata document client for rawURL: it was made from
// a document (registrationType is wantType) and records that URL. The upsert is keyed by the id derived
// from the URL, so a row that is anything else under that id was not written by this URL's document and
// must not be used as it.
func RowIsFor(registrationType, wantType string, metadataURL *string, rawURL string) bool {
	return registrationType == wantType && metadataURL != nil && *metadataURL == rawURL
}
