package trustedtoken

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"

	"github.com/supatype/server/internal/utilities"
)

// maxRedirects is how many redirects a key set fetch follows.
const maxRedirects = 3

// errFetchFailed is every fetch failure, whatever the cause. It says nothing about the address it
// tried, so the answer to a bad address is the same as the answer to an unreachable one and the
// fetch cannot be used to map a private network.
var errFetchFailed = errors.New("key set could not be fetched")

// blockedPrefixes are address ranges a key set is never fetched from, beyond what net/netip
// classifies: carrier-grade NAT, the NAT64 ranges, the "this network" block and the reserved block.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// blockedAddress reports whether a connection to ip must be refused.
func blockedAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// refuseInternalAddress is the dialer's Control function. It runs on the address the connection
// is really about to use, after name resolution, so a name that resolves to a public address when
// checked and to a private one when connected (DNS rebinding) is still refused.
func refuseInternalAddress(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errFetchFailed
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || blockedAddress(ip) {
		return errFetchFailed
	}
	return nil
}

// newFetchClient builds the client for one key set fetch. It ignores proxy settings in the
// environment, refuses internal addresses at connect time, and re-checks every redirect.
func newFetchClient() *http.Client {
	dialer := &net.Dialer{Timeout: FetchTimeout, Control: refuseInternalAddress}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   FetchTimeout,
		ResponseHeaderTimeout: FetchTimeout,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Timeout:       FetchTimeout,
		Transport:     transport,
		CheckRedirect: checkRedirect,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errFetchFailed
	}
	if err := utilities.ValidateOAuthURL(req.URL.String()); err != nil {
		return errFetchFailed
	}
	return nil
}

// FetchKeySet is the default Fetcher. It takes https addresses only, never connects to a private,
// loopback, link-local, carrier-grade NAT, NAT64, unspecified or multicast address, and caps time
// and size. Every failure is the same generic error.
func FetchKeySet(ctx context.Context, address string) ([]byte, error) {
	if err := utilities.ValidateOAuthURL(address); err != nil {
		return nil, errFetchFailed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errFetchFailed
	}
	req.Header.Set("User-Agent", "Supatype-Server/1.0")
	req.Header.Set("Accept", "application/json")

	client := newFetchClient()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return nil, errFetchFailed
	}
	defer resp.Body.Close()
	return readCapped(resp, MaxKeySetBytes)
}

// readCapped reads a successful response body of at most limit bytes.
func readCapped(resp *http.Response, limit int64) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, errFetchFailed
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errFetchFailed
	}
	if int64(len(body)) > limit {
		return nil, errors.New("key set is larger than the size cap")
	}
	return body, nil
}
