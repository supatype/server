package utilities

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/cimd"
)

// ValidateOAuthURL validates that a URL is safe for OAuth/OIDC operations
// and protects against SSRF attacks by blocking private IPs and metadata endpoints
func ValidateOAuthURL(urlStr string) error {
	// Parse the URL
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"Invalid URL format",
		).WithInternalError(err)
	}

	// Enforce HTTPS
	if parsedURL.Scheme != "https" {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL must use HTTPS",
		)
	}

	// Extract hostname
	hostname := parsedURL.Hostname()
	if hostname == "" {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL must have a valid hostname",
		)
	}

	return ValidatePublicHost(hostname)
}

// ValidatePublicHost rejects a hostname that is localhost or resolves to any
// address that is not globally routable.
func ValidatePublicHost(hostname string) error {
	hostname = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if hostname == "" {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL must have a valid hostname",
		)
	}

	// Check for localhost and loopback
	if isLocalhost(hostname) {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot point to localhost or loopback addresses",
		)
	}

	// Validate an IP literal without a DNS lookup.
	if addr, err := netip.ParseAddr(hostname); err == nil {
		return validateAddr(addr)
	}

	// Resolve hostname to IP addresses
	ips, err := net.LookupIP(hostname)
	if err != nil {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"Unable to resolve hostname",
		).WithInternalError(err)
	}

	// Check each resolved IP
	for _, ip := range ips {
		if err := validateIP(ip); err != nil {
			return err
		}
	}

	return nil
}

// isLocalhost checks if the hostname is localhost or a loopback address
func isLocalhost(hostname string) bool {
	hostname = strings.ToLower(hostname)

	localhostVariants := []string{
		"localhost",
		"127.0.0.1",
		"::1",
		"0.0.0.0",
		"::",
	}

	for _, variant := range localhostVariants {
		if hostname == variant {
			return true
		}
	}

	// Check for localhost subdomains like "foo.localhost"
	if strings.HasSuffix(hostname, ".localhost") {
		return true
	}

	return false
}

// validateIP checks if an IP address is safe for OAuth/OIDC operations.
func validateIP(ip net.IP) error {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL resolved to an invalid IP address",
		)
	}
	return validateAddr(addr)
}

// validateAddr checks one resolved address against the server's single address policy.
func validateAddr(addr netip.Addr) error {
	addr = addr.Unmap().WithZone("")

	if addr.IsLoopback() {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot resolve to loopback addresses",
		)
	}

	// Block private network addresses (RFC 1918, fc00::/7)
	if addr.IsPrivate() {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot resolve to private network addresses",
		)
	}

	// Block link-local addresses (169.254.0.0/16, fe80::/10)
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot resolve to link-local addresses",
		)
	}

	// Block multicast addresses
	if addr.IsMulticast() {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot resolve to multicast addresses",
		)
	}

	// Block unspecified addresses (0.0.0.0, ::)
	if addr.IsUnspecified() {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot resolve to unspecified addresses",
		)
	}

	// Block CGNAT, benchmark, documentation, reserved and other non-public ranges.
	if !cimd.PublicIP(addr) {
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeValidationFailed,
			"URL cannot resolve to a private or reserved network address",
		)
	}

	return nil
}

// FetchURLWithTimeout fetches a URL with timeout and SSRF protection.
// The transport connects only to public addresses at dial time and does not follow redirects.
func FetchURLWithTimeout(ctx context.Context, urlStr string, timeout time.Duration) (*http.Response, error) {
	// Validate URL first
	if err := ValidateOAuthURL(urlStr); err != nil {
		return nil, err
	}

	client := &http.Client{
		Timeout:   timeout,
		Transport: &ssrfProtectedTransport{base: cimd.NewGuardedTransport(timeout)},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Create request with context
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, apierrors.NewInternalServerError(
			"Failed to create HTTP request",
		).WithInternalError(err)
	}

	// Named for the service actually making the request. This goes out to the
	// identity provider's discovery and JWKS endpoints, so it lands in somebody
	// else's access log under whatever name it carries.
	req.Header.Set("User-Agent", "Supatype-Server/1.0")
	req.Header.Set("Accept", "application/json")

	// Execute request
	resp, err := client.Do(req)
	if err != nil {
		return nil, apierrors.NewInternalServerError(
			"Failed to fetch URL",
		).WithInternalError(err)
	}

	return resp, nil
}

// ssrfProtectedTransport re-validates the URL before delegating to the guarded dialer.
type ssrfProtectedTransport struct {
	base http.RoundTripper
}

func (t *ssrfProtectedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := ValidateOAuthURL(req.URL.String()); err != nil {
		return nil, fmt.Errorf("SSRF protection: %w", err)
	}

	return t.base.RoundTrip(req)
}
