package cimd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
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
}

// errBlockedAddress is returned by the dialer for an address that is not public.
var errBlockedAddress = errors.New("client_id URL resolves to an address that is not public")

// NewHTTPFetcher returns a fetcher with the production guard.
func NewHTTPFetcher() *HTTPFetcher {
	return newHTTPFetcher(PublicIP, FetchTimeout, nil)
}

// newHTTPFetcher builds the fetcher. allow decides which addresses may be dialled, and tlsConfig
// replaces the default TLS settings; both exist so tests can reach a local server.
func newHTTPFetcher(allow func(netip.Addr) bool, timeout time.Duration, tlsConfig *tls.Config) *HTTPFetcher {
	dialer := &net.Dialer{
		Timeout: timeout,
		// Control runs for every address a dial is about to connect to, after name resolution, so the
		// check holds against a name that resolves differently from one lookup to the next (DNS
		// rebinding) and against a name that resolves to several addresses.
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errBlockedAddress
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || !allow(ip) {
				return errBlockedAddress
			}
			return nil
		},
	}
	transport := &http.Transport{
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
	return &HTTPFetcher{client: &http.Client{
		Transport: transport,
		Timeout:   timeout,
		// A redirect is an answer, not something to follow: it could lead anywhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Fetch gets and validates the document at clientIDURL.
func (f *HTTPFetcher) Fetch(ctx context.Context, clientIDURL string) (*Result, error) {
	if _, err := ValidateURL(clientIDURL); err != nil {
		return nil, invalid(err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientIDURL, nil)
	if err != nil {
		return nil, invalid("client_id is not a valid URL")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, errBlockedAddress) {
			return nil, invalid(errBlockedAddress.Error())
		}
		return nil, transient(fmt.Sprintf("could not fetch the client metadata document: %s", errorKind(err)))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp.StatusCode)
	}
	body, err := readCapped(resp.Body)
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
func statusError(code int) error {
	if code >= 500 {
		return transient(fmt.Sprintf("the client metadata document server answered %d", code))
	}
	return invalid(fmt.Sprintf("the client metadata document URL answered %d, want 200", code))
}

// readCapped reads at most MaxDocumentBytes and fails on anything longer.
func readCapped(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxDocumentBytes+1))
	if err != nil {
		return nil, transient("could not read the client metadata document")
	}
	if len(body) > MaxDocumentBytes {
		return nil, invalid("the client metadata document is larger than 5 KiB")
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
