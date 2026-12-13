package cimd

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

// Result is a fetched and validated document with the time it may be reused for.
type Result struct {
	Document *Document
	TTL      time.Duration
}

// Fetcher gets a client's metadata document from its URL.
type Fetcher interface {
	Fetch(ctx context.Context, clientIDURL string) (*Result, error)
}

// HTTPFetcher fetches over https with the guard from the app MCP contract, section 8.6: https only,
// every address the connection is made to is public, a 5 second timeout, a 5 KiB body, and no
// redirects.
type HTTPFetcher struct {
	client *http.Client
	// anyPort lets a test reach a server on a port other than 443.
	anyPort bool
}

// ErrBlockedAddress is returned by the dialer for an address that is not public.
var ErrBlockedAddress = errors.New("the address is not public")

// NewHTTPFetcher returns a fetcher with the production guard.
func NewHTTPFetcher() *HTTPFetcher {
	return newHTTPFetcher(PublicIP, FetchTimeout, nil)
}

// NewGuardedTransport is the transport for any outbound fetch of an address a caller chose: it
// connects only to public addresses (PublicIP, judged on the address actually connected to), never
// uses a proxy, and keeps no connection open between requests. Every fetch of such an address in the
// server goes through it, so there is one address policy.
func NewGuardedTransport(timeout time.Duration) *http.Transport {
	return newGuardedTransport(PublicIP, timeout, nil)
}

// newHTTPFetcher builds the fetcher. allow decides which addresses may be dialled, and tlsConfig
// replaces the default TLS settings; both exist so tests can reach a local server.
func newHTTPFetcher(allow func(netip.Addr) bool, timeout time.Duration, tlsConfig *tls.Config) *HTTPFetcher {
	return &HTTPFetcher{anyPort: tlsConfig != nil, client: &http.Client{
		Transport: newGuardedTransport(allow, timeout, tlsConfig),
		Timeout:   timeout,
		// A redirect is an answer, not something to follow: it could lead anywhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func newGuardedTransport(allow func(netip.Addr) bool, timeout time.Duration, tlsConfig *tls.Config) *http.Transport {
	dialer := &net.Dialer{
		Timeout: timeout,
		// Control runs for every address a dial is about to connect to, after name resolution, so the
		// check holds against a name that resolves differently from one lookup to the next (DNS
		// rebinding) and against a name that resolves to several addresses.
		Control: func(_, address string, _ syscall.RawConn) error {
			// A dial address is always host:port. Were it not, host would be empty, fail to parse and be blocked.
			host, _, _ := net.SplitHostPort(address)
			ip, err := netip.ParseAddr(host)
			if err != nil || !allow(ip) {
				return ErrBlockedAddress
			}
			return nil
		},
	}
	return &http.Transport{
		// Never go through a proxy: the proxy would be dialled, and could reach anything.
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSClientConfig:        tlsConfig,
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		DisableKeepAlives:      true,
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: 16 * 1024,
	}
}

// Fetch gets and validates the document at clientIDURL.
func (f *HTTPFetcher) Fetch(ctx context.Context, clientIDURL string) (*Result, error) {
	u, err := validateURL(clientIDURL, f.anyPort)
	if err != nil {
		return nil, invalid(err.Error())
	}
	// Built from the URL that was just validated, so there is no second parse to fail.
	req := (&http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: http.Header{}}).WithContext(ctx)
	req.Header.Set("Accept", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			return nil, fetchFailed(false, "%q: client_id URL resolves to an address that is not public", clientIDURL)
		}
		return nil, fetchFailed(true, "%q: %s", clientIDURL, errorKind(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(clientIDURL, resp.StatusCode)
	}
	body, err := readCapped(clientIDURL, resp.Body)
	if err != nil {
		return nil, err
	}
	doc, err := ParseDocument(body, clientIDURL)
	if err != nil {
		return nil, err
	}
	return &Result{Document: doc, TTL: CacheLifetime(resp.Header, time.Now())}, nil
}

// statusError is a 5xx as transient and anything else, redirects included, as a bad document URL.
func statusError(clientIDURL string, code int) error {
	return fetchFailed(code >= 500, "%q: answered %d", clientIDURL, code)
}

// fetchFailedMessage is all a caller is told of a failed fetch. What the remote host did (an address it
// resolves to, a status, a size) is probing information about this server's network, so it goes to the
// log and not to the client that supplied the URL.
const fetchFailedMessage = "could not fetch the client metadata document"

// fetchFailed logs the detail and returns the one message, transient or not.
func fetchFailed(isTransient bool, format string, args ...any) *Error {
	logrus.Warnf("cimd: fetch failed: "+format, args...)
	if isTransient {
		return transient(fetchFailedMessage)
	}
	return invalid(fetchFailedMessage)
}

// readCapped reads at most MaxDocumentBytes and fails on anything longer.
func readCapped(clientIDURL string, r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxDocumentBytes+1))
	if err != nil {
		return nil, fetchFailed(true, "%q: read failed: %v", clientIDURL, err)
	}
	if len(body) > MaxDocumentBytes {
		return nil, fetchFailed(false, "%q: document larger than %d bytes", clientIDURL, MaxDocumentBytes)
	}
	return body, nil
}

// errorKind names a transport failure without echoing text from the remote host.
func errorKind(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	default:
		return "connection failed"
	}
}
